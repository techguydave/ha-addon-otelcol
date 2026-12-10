package homeassistantreceiver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/receiver/receivertest"
)

// A real trace/get payload shape (trimmed) from Home Assistant.
const sampleTrace = `{
  "domain": "automation", "item_id": "1791864237116", "run_id": "r2",
  "state": "stopped", "script_execution": "finished",
  "trigger": "time pattern", "last_step": "action/2",
  "timestamp": {"start": "2026-11-24T21:05:00.100000+00:00", "finish": "2026-11-24T21:05:00.400000+00:00"},
  "context": {"id": "01KAV3RQ5Y2G3H4J5K6M7N8P9Q", "parent_id": null, "user_id": null},
  "config": {
    "alias": "Cilindro gestao inteligente",
    "triggers": [{"trigger": "time_pattern", "minutes": "/5"}],
    "actions": [
      {"alias": "Ligar resistencia", "action": "switch.turn_on"},
      {"if": [{"condition": "state", "entity_id": "input_boolean.x", "state": "on"}], "then": []},
      {"action": "script.x"}
    ]
  },
  "trace": {
    "trigger/0": [{"path": "trigger/0", "timestamp": "2026-11-24T21:05:00.100000+00:00"}],
    "action/0": [{"path": "action/0", "timestamp": "2026-11-24T21:05:00.150000+00:00", "changed_variables": {"modo": "inverno", "trigger": {"id": "0"}}}],
    "action/1": [{"path": "action/1", "timestamp": "2026-11-24T21:05:00.180000+00:00"}],
    "action/1/if": [{"path": "action/1/if", "timestamp": "2026-11-24T21:05:00.190000+00:00", "result": {"result": false, "params": {"x": 1}}}],
    "action/1/if/condition/0": [{"path": "action/1/if/condition/0", "timestamp": "2026-11-24T21:05:00.200000+00:00", "error": "boom"}],
    "action/2": [{"path": "action/2", "timestamp": "2026-11-24T21:05:00.300000+00:00",
                  "child_id": {"domain": "script", "item_id": "x", "run_id": "c1"}}]
  }
}`

func TestToTraces(t *testing.T) {
	var d traceDetail
	if err := json.Unmarshal([]byte(sampleTrace), &d); err != nil {
		t.Fatal(err)
	}
	d.ChildContexts = map[string]string{"c1": "01KAV3RQ5Y2G3H4J5K6M7N8P9R"}
	spans := toTraces(d, stepOptions{Nested: true, Redact: DefaultRedactKeys}).ResourceSpans().At(0).ScopeSpans().At(0).Spans()
	if spans.Len() != 7 {
		t.Fatalf("want root + 6 steps, got %d", spans.Len())
	}
	root := spans.At(0)
	if root.Name() != "automation Cilindro gestao inteligente" {
		t.Errorf("root name %q", root.Name())
	}
	if got := root.EndTimestamp().AsTime().Sub(root.StartTimestamp().AsTime()); got != 300*time.Millisecond {
		t.Errorf("root duration %v", got)
	}
	want, _ := ulidBytes("01KAV3RQ5Y2G3H4J5K6M7N8P9Q")
	if root.TraceID() != want {
		t.Errorf("trace id not derived from the context ULID")
	}
	// name, parent index, end (ms after 21:05:00)
	steps := []struct {
		name   string
		parent int
		endMs  int
	}{
		{"trigger 0: time_pattern", 0, 150},
		{"action 0: Ligar resistencia", 0, 180},
		{"action 1: if", 0, 300},
		{"if", 3, 300},
		{"condition 0: state", 4, 300},
		{"action 2: script.x", 0, 400},
	}
	base := time.Date(2026, 11, 24, 21, 5, 0, 0, time.UTC)
	for i, w := range steps {
		s := spans.At(i + 1)
		if s.Name() != w.name {
			t.Errorf("step %d name %q, want %q", i+1, s.Name(), w.name)
		}
		if s.ParentSpanID() != spans.At(w.parent).SpanID() || s.TraceID() != root.TraceID() {
			t.Errorf("step %q: wrong parent", w.name)
		}
		if e := s.EndTimestamp().AsTime(); !e.Equal(base.Add(time.Duration(w.endMs) * time.Millisecond)) {
			t.Errorf("step %q ends at %v", w.name, e)
		}
	}
	if spans.At(5).Status().Code() != ptrace.StatusCodeError || spans.At(5).Status().Message() != "boom" {
		t.Errorf("step error not mapped")
	}
	if v, ok := spans.At(4).Attributes().Get("homeassistant.step.result.result"); !ok || v.Bool() {
		t.Error("if step: want homeassistant.step.result.result=false")
	}
	if v, ok := spans.At(4).Attributes().Get("homeassistant.step.result.params.x"); !ok || v.Int() != 1 {
		t.Error("nested result values must be flattened: want homeassistant.step.result.params.x=1")
	}
	if v, _ := root.Attributes().Get("homeassistant.last_step"); v.Str() != "action/2" {
		t.Errorf("last_step %q", v.Str())
	}
	if v, _ := spans.At(2).Attributes().Get("homeassistant.step.variables.modo"); v.Str() != "inverno" {
		t.Errorf("step variable modo = %q", v.Str())
	}
	if v, _ := spans.At(2).Attributes().Get("homeassistant.step.variables.trigger.id"); v.Str() != "0" {
		t.Errorf("nested variable trigger.id = %q", v.Str())
	}
	if v, _ := spans.At(5).Attributes().Get("error.type"); v.Str() != "_OTHER" {
		t.Errorf("failed step error.type = %q", v.Str())
	}
	if l := spans.At(6).Links(); l.Len() != 1 || l.At(0).TraceID() != traceIDFor("01KAV3RQ5Y2G3H4J5K6M7N8P9R", "c1") || l.At(0).SpanID() != spanIDFor("c1", "root") {
		t.Error("step that started a script must link to the script run's root span")
	}
	if v, _ := spans.At(6).Attributes().Get("homeassistant.step.child"); v.Str() != "script.x/c1" {
		t.Errorf("child link %q", v.Str())
	}
}

// The service call step of a real run (Living Room Lights Sync, a Hue scene) and its trigger.
const serviceCallTrace = `{
  "domain": "automation", "item_id": "1758135617773", "run_id": "118a62d8",
  "state": "stopped", "script_execution": "finished", "last_step": "action/0/choose/0/sequence/0",
  "timestamp": {"start": "2026-12-10T19:16:31.176533+00:00", "finish": "2026-12-10T19:16:31.280774+00:00"},
  "context": {"id": "01M9GP5FT8EGD4AD63ZQK33HG7", "parent_id": "01M9GP5FT86PV9BWX6GERF38N7", "user_id": null},
  "config": {"alias": "Living Room Lights Sync"},
  "trace": {
    "trigger/0": [{"path": "trigger/0", "timestamp": "2026-12-10T19:16:31.176594+00:00", "changed_variables": {
      "this": {"entity_id": "automation.living_room_lights_sync", "state": "on"},
      "trigger": {"id": "fullbright", "idx": "0", "alias": null, "platform": "device", "event": {
        "event_type": "lutron_caseta_button_event",
        "data": {"serial": 66389398, "button_number": null, "button_type": "Full Bright", "action": "press"}}}}}],
    "action/0": [{"path": "action/0", "timestamp": "2026-12-10T19:16:31.176908+00:00",
      "changed_variables": {"context": {"id": "01M9GP5FT8EGD4AD63ZQK33HG7"}}, "result": {"choice": 0}}],
    "action/0/choose/0/sequence/0": [{"path": "action/0/choose/0/sequence/0", "timestamp": "2026-12-10T19:16:31.177147+00:00",
      "result": {"params": {"domain": "hue", "service": "activate_scene",
        "service_data": {"transition": 3, "entity_id": ["scene.living_room_bright"]},
        "target": {"entity_id": ["scene.living_room_bright"]}}, "running_script": false}}]
  }
}`

func stepSpans(t *testing.T, payload string, opts stepOptions) map[string]pcommon.Map {
	t.Helper()
	var d traceDetail
	if err := json.Unmarshal([]byte(payload), &d); err != nil {
		t.Fatal(err)
	}
	spans := toTraces(d, opts).ResourceSpans().At(0).ScopeSpans().At(0).Spans()
	out := map[string]pcommon.Map{}
	for i := 1; i < spans.Len(); i++ {
		p, _ := spans.At(i).Attributes().Get(AttrHomeassistantStepPath)
		out[p.Str()] = spans.At(i).Attributes()
	}
	return out
}

func TestStepDetails(t *testing.T) {
	steps := stepSpans(t, serviceCallTrace, stepOptions{Nested: true, Redact: DefaultRedactKeys})
	call := steps["action/0/choose/0/sequence/0"]
	for k, want := range map[string]any{
		"homeassistant.step.result.params.domain":                  "hue",
		"homeassistant.step.result.params.service":                 "activate_scene",
		"homeassistant.step.result.params.service_data.transition": int64(3),
		"homeassistant.step.result.running_script":                 false,
	} {
		v, ok := call.Get(k)
		if !ok || v.AsRaw() != want {
			t.Errorf("%s = %v, want %v", k, v.AsRaw(), want)
		}
	}
	for _, k := range []string{"homeassistant.step.result.params.service_data.entity_id", "homeassistant.step.result.params.target.entity_id"} {
		v, ok := call.Get(k)
		if !ok || v.Type() != pcommon.ValueTypeSlice || v.Slice().Len() != 1 || v.Slice().At(0).Str() != "scene.living_room_bright" {
			t.Errorf("%s: want [scene.living_room_bright], got %v", k, v.AsRaw())
		}
	}
	if call.Len() != 7 { // path + 6 details
		t.Errorf("service call step has %d attributes: %v", call.Len(), call.AsRaw())
	}

	trig := steps["trigger/0"]
	if v, _ := trig.Get("homeassistant.step.variables.trigger.event.data.button_type"); v.Str() != "Full Bright" {
		t.Errorf("trigger button_type = %q", v.Str())
	}
	if v, _ := trig.Get("homeassistant.step.variables.trigger.event.data.serial"); v.Type() != pcommon.ValueTypeInt || v.Int() != 66389398 {
		t.Errorf("serial must be an integer, got %v", v.AsRaw())
	}
	for _, k := range []string{"homeassistant.step.variables.this.state", "homeassistant.step.variables.trigger.alias", "homeassistant.step.variables.trigger.event.data.button_number"} {
		if _, ok := trig.Get(k); ok {
			t.Errorf("%s must be left out (this variable / null)", k)
		}
	}
	if _, ok := steps["action/0"].Get("homeassistant.step.variables.context.id"); ok {
		t.Error("the context variable must be skipped")
	}
	if v, _ := steps["action/0"].Get("homeassistant.step.result.choice"); v.Int() != 0 || v.Type() != pcommon.ValueTypeInt {
		t.Errorf("choice = %v", v.AsRaw())
	}
	for _, a := range steps {
		if _, ok := a.Get(AttrHomeassistantStepTruncated); ok {
			t.Error("nothing was cut")
		}
	}
}

func TestStepDetailsOff(t *testing.T) {
	call := stepSpans(t, serviceCallTrace, stepOptions{Redact: DefaultRedactKeys})["action/0/choose/0/sequence/0"]
	if _, ok := call.Get("homeassistant.step.result.params.domain"); ok {
		t.Error("step_details off must keep only top-level plain values")
	}
	if v, ok := call.Get("homeassistant.step.result.running_script"); !ok || v.Bool() {
		t.Error("running_script must stay")
	}
}

func TestStepDetailsRedactAndLimits(t *testing.T) {
	data := map[string]any{"code": "1234", "User_Password": "hunter2", "entity_id": "lock.front_door"}
	big := map[string]any{}
	for i := range 100 {
		big[fmt.Sprintf("k%03d", i)] = float64(i)
	}
	deep := map[string]any{"a": map[string]any{"b": map[string]any{"c": map[string]any{"d": map[string]any{"e": map[string]any{"f": "x"}}}}}}
	long := strings.Repeat("é", maxStepValueLen) // 2 bytes each
	f := func(values map[string]any) (pcommon.Map, bool) {
		m := pcommon.NewMap()
		fl := flattener{opts: stepOptions{Nested: true, Redact: DefaultRedactKeys}, attrs: m}
		fl.putAll("p", values, nil)
		return m, fl.truncated
	}

	m, cut := f(map[string]any{"params": map[string]any{"service_data": data}})
	for k, want := range map[string]string{"p.params.service_data.code": redacted, "p.params.service_data.User_Password": redacted, "p.params.service_data.entity_id": "lock.front_door"} {
		if v, _ := m.Get(k); v.Str() != want {
			t.Errorf("%s = %q, want %q", k, v.Str(), want)
		}
	}
	if cut {
		t.Error("redaction is not truncation")
	}
	if m, cut = f(big); m.Len() != maxStepAttrs || !cut {
		t.Errorf("want %d attributes and truncated, got %d, %v", maxStepAttrs, m.Len(), cut)
	}
	if _, ok := m.Get("p.k000"); !ok {
		t.Error("keys are kept in sorted order")
	}
	if m, cut = f(deep); m.Len() != 0 || !cut {
		t.Errorf("values deeper than %d levels are cut: %v", maxStepDepth, m.AsRaw())
	}
	m, cut = f(map[string]any{"s": long})
	if v, _ := m.Get("p.s"); len(v.Str()) > maxStepValueLen || !utf8.ValidString(v.Str()) || !cut {
		t.Errorf("long string: %d bytes, valid utf8 %v, truncated %v", len(v.Str()), utf8.ValidString(v.Str()), cut)
	}
	m, _ = f(map[string]any{"mixed": []any{"a", 1.0, true}, "nums": []any{1.5, 2.0}, "objs": []any{map[string]any{"x": "y"}}})
	if v, _ := m.Get("p.mixed"); v.Slice().At(1).Str() != "1" || v.Slice().At(2).Str() != "true" {
		t.Errorf("mixed list as strings: %v", v.AsRaw())
	}
	if v, _ := m.Get("p.nums"); v.Slice().At(0).Double() != 1.5 || v.Slice().At(1).Double() != 2 {
		t.Errorf("non-integer number list stays double: %v", v.AsRaw())
	}
	if v, _ := m.Get("p.objs.0.x"); v.Str() != "y" {
		t.Errorf("list of maps nests by index: %v", m.AsRaw())
	}
}

func TestStepName(t *testing.T) {
	var cfg map[string]any
	_ = json.Unmarshal([]byte(`{"actions": [{"choose": [{"alias": "Sol forte", "conditions": [
		{"condition": "numeric_state", "entity_id": "sensor.solar"},
		{"condition": "state", "entity_id": ["switch.a", "switch.b"]}]}]}]}`), &cfg)
	for path, want := range map[string]string{
		"action/0/choose/0":                          "choose 0: Sol forte",
		"action/0/choose/0/conditions/0":             "conditions 0: numeric_state",
		"action/0/choose/0/conditions/0/entity_id/0": "entity_id 0: sensor.solar",
		"action/0/choose/0/conditions/1/entity_id/1": "entity_id 1: switch.b",
		"action/0/choose/9":                          "choose 9",
		"action/0":                                   "action 0: choose",
	} {
		if got := stepName(path, cfg); got != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
	if got := stepName("action/0/choose/1/sequence/0", nil); got != "sequence 0" {
		t.Errorf("no config: got %q", got)
	}
}

func TestTraceIDFallback(t *testing.T) {
	if traceIDFor("not-a-ulid", "r1") == traceIDFor("not-a-ulid", "r2") {
		t.Fatal("fallback trace ids must differ per run")
	}
}

// fakeHA speaks enough of the WebSocket API: auth, trace/list, trace/get.
type runList struct {
	mu  sync.Mutex
	ids []string
}

func (r *runList) add(id string) { r.mu.Lock(); r.ids = append(r.ids, id); r.mu.Unlock() }

func (r *runList) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.ids...)
}

func fakeHA(t *testing.T, runs *runList) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		_ = wsjson.Write(ctx, c, map[string]string{"type": "auth_required"})
		var auth map[string]string
		if wsjson.Read(ctx, c, &auth) != nil || auth["access_token"] != "secret" {
			_ = wsjson.Write(ctx, c, map[string]string{"type": "auth_invalid"})
			return
		}
		_ = wsjson.Write(ctx, c, map[string]string{"type": "auth_ok"})
		for {
			var cmd map[string]any
			if wsjson.Read(ctx, c, &cmd) != nil {
				return
			}
			var result any = []any{}
			switch cmd["type"] {
			case "trace/list":
				if cmd["domain"] == "automation" {
					var l []traceSummary
					for _, id := range runs.all() {
						l = append(l, traceSummary{Domain: "automation", ItemID: "1791864237116", RunID: id, State: "stopped"})
					}
					result = l
				}
			case "get_states":
				result = json.RawMessage(`[
					{"entity_id": "sensor.sala_temp", "state": "21.5", "last_updated": "2026-11-25T10:00:00+00:00", "attributes": {"device_class": "temperature", "unit_of_measurement": "°C", "friendly_name": "Sala"}},
					{"entity_id": "switch.bomba", "state": "on", "attributes": {}},
					{"entity_id": "device_tracker.termometro", "state": "home", "attributes": {"mac": "AA:BB:CC:DD:EE:01", "ip": "192.168.1.20"}},
					{"entity_id": "device_tracker.bomba", "state": "home", "attributes": {"mac": "AA:BB:CC:DD:EE:02", "ip": "192.168.1.21"}},
					{"entity_id": "climate.sala", "state": "heat", "attributes": {"current_temperature": 21.5, "min_temp": 7, "max": 30, "supported_features": 17, "hvac_action": "heating"}},
					{"entity_id": "person.ana", "state": "not_home", "attributes": {"latitude": 38.7, "longitude": -9.1, "vertical_accuracy": 3}},
					{"entity_id": "input_text.nota", "state": "texto livre", "attributes": {}},
					{"entity_id": "sensor.last_boot", "state": "2026-11-26T00:21:27+00:00", "attributes": {"device_class": "timestamp"}},
					{"entity_id": "sensor.texto", "state": "abc", "attributes": {}},
					{"entity_id": "sensor.morto", "state": "unavailable", "attributes": {"device_class": "power"}},
					{"entity_id": "sensor.ignorado", "state": "1", "attributes": {}}]`)
			case "config/entity_registry/list":
				result = json.RawMessage(`[{"entity_id": "sensor.sala_temp", "device_id": "d1", "platform": "zha"},
					{"entity_id": "switch.bomba", "device_id": "d2", "platform": "shelly"},
					{"entity_id": "device_tracker.bomba", "device_id": "d2", "platform": "unifi"}]`)
			case "config/device_registry/list":
				result = json.RawMessage(`[{"id": "d1", "name": "Termometro", "manufacturer": "Aqara", "model": "T1", "area_id": "sala",
					 "connections": [["zigbee", "00:11"], ["mac", "AA:BB:CC:DD:EE:01"]]},
					{"id": "d2", "name": "Bomba", "connections": []}]`)
			case "config/area_registry/list":
				result = json.RawMessage(`[{"area_id": "sala", "name": "Sala", "floor_id": "r0"}]`)
			case "config/floor_registry/list":
				result = json.RawMessage(`[{"floor_id": "r0", "name": "Rés-do-chão"}]`)
			case "trace/get":
				result = json.RawMessage(strings.Replace(sampleTrace, `"run_id": "r2"`, `"run_id": "`+cmd["run_id"].(string)+`"`, 1))
			}
			_ = wsjson.Write(ctx, c, map[string]any{"id": cmd["id"], "type": "result", "success": true, "result": result})
			if cmd["type"] == "subscribe_events" {
				for _, ev := range []string{
					`{"event_type": "state_changed", "data": {}, "time_fired": "2026-11-25T10:00:00+00:00", "context": {"id": "01KAV3RQ5Y2G3H4J5K6M7N8P9Q"}}`,
					`{"event_type": "call_service", "origin": "LOCAL", "time_fired": "2026-11-25T10:00:01+00:00",
					  "data": {"domain": "switch", "service": "turn_on", "service_data": {"entity_id": "switch.bomba"}},
					  "context": {"id": "01KAV3RQ5Y2G3H4J5K6M7N8P9Q", "parent_id": null, "user_id": "u1"}}`,
				} {
					_ = wsjson.Write(ctx, c, map[string]any{"id": cmd["id"], "type": "event", "event": json.RawMessage(ev)})
				}
			}
		}
	}))
}

func TestReceiverEmitsOnlyNewRuns(t *testing.T) {
	runs := &runList{ids: []string{"old1"}}
	srv := fakeHA(t, runs)
	defer srv.Close()

	cfg := createDefaultConfig().(*Config)
	cfg.Endpoint = "ws" + strings.TrimPrefix(srv.URL, "http")
	cfg.Token = "secret"
	cfg.PollInterval = 20 * time.Millisecond
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	sink := new(consumertest.TracesSink)
	r, err := NewFactory().CreateTraces(context.Background(), receivertest.NewNopSettings(componentType), cfg, sink)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(context.Background(), componenttest.NewNopHost()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Shutdown(context.Background()) }()

	time.Sleep(100 * time.Millisecond) // primed: old1 must not be replayed
	if n := sink.SpanCount(); n != 0 {
		t.Fatalf("replayed runs stored before start: %d spans", n)
	}
	runs.add("new1")
	deadline := time.Now().Add(2 * time.Second)
	for sink.SpanCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := len(sink.AllTraces()); n != 1 {
		t.Fatalf("want exactly the new run, got %d traces", n)
	}
}

func TestConfigValidate(t *testing.T) {
	if err := (&Config{}).Validate(); err == nil {
		t.Fatal("empty config must be invalid")
	}
}

// A run still in the store must not be re-exported however old it is; a run that left
// the store is forgotten.
func TestPollKeepsListedRunsForgetsGoneOnes(t *testing.T) {
	runs := &runList{ids: []string{"old1"}}
	srv := fakeHA(t, runs)
	defer srv.Close()
	ctx := context.Background()
	c, err := dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	sink := new(consumertest.TracesSink)
	cfg := createDefaultConfig().(*Config)
	r := newReceiver(receivertest.NewNopSettings(componentType), cfg, sink)
	r.primed = true
	r.seen["automation/1791864237116/old1"] = time.Now().Add(-48 * time.Hour)
	r.seen["automation/1791864237116/gone"] = time.Now().Add(-time.Minute)
	if err := r.poll(ctx, c); err != nil {
		t.Fatal(err)
	}
	if n := sink.SpanCount(); n != 0 {
		t.Fatalf("re-exported a run still in the store: %d spans", n)
	}
	if _, ok := r.seen["automation/1791864237116/gone"]; ok {
		t.Fatal("kept a run Home Assistant no longer lists")
	}
	if _, ok := r.seen["automation/1791864237116/old1"]; !ok {
		t.Fatal("forgot a listed run")
	}
}

func TestStatsReceiver(t *testing.T) {
	sup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		stats := `{"data": {"cpu_percent": 150, "memory_usage": 1000, "network_rx": 1, "network_tx": 2, "blk_read": 3, "blk_write": 4}}`
		switch r.URL.Path {
		case "/addons":
			_, _ = w.Write([]byte(`{"data": {"addons": [{"slug": "core_ssh", "state": "started"}, {"slug": "off", "state": "stopped"}]}}`))
		case "/core/stats", "/supervisor/stats", "/addons/core_ssh/stats":
			_, _ = w.Write([]byte(stats))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer sup.Close()
	cfg := createDefaultConfig().(*Config)
	cfg.SupervisorEndpoint, cfg.Token, cfg.Containers = sup.URL, "secret", true
	sink := new(consumertest.MetricsSink)
	r := newStatsReceiver(receivertest.NewNopSettings(componentType), cfg, sink)
	md, err := r.scrape(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rms := md.ResourceMetrics()
	if rms.Len() != 3 {
		t.Fatalf("want a resource each for core, supervisor and the started add-on, got %d", rms.Len())
	}
	rm := rms.At(2)
	if v, _ := rm.Resource().Attributes().Get("container.name"); v.Str() != "addon_core_ssh" {
		t.Errorf("resource container.name = %q", v.Str())
	}
	ms := rm.ScopeMetrics().At(0).Metrics()
	if ms.At(0).Name() != "container.cpu.usage" || ms.At(0).Gauge().DataPoints().At(0).DoubleValue() != 1.5 {
		t.Errorf("cpu: %s %v", ms.At(0).Name(), ms.At(0).Gauge().DataPoints().At(0).DoubleValue())
	}
	if _, ok := ms.At(0).Gauge().DataPoints().At(0).Attributes().Get("container.name"); ok {
		t.Error("container.name belongs on the resource, not the data point")
	}
	if n := ms.At(3).Sum().DataPoints().Len(); ms.At(3).Name() != "container.network.io" || n != 2 {
		t.Errorf("network.io points: %d", n)
	}
}

func TestEntityMetrics(t *testing.T) {
	srv := fakeHA(t, &runList{})
	defer srv.Close()
	cfg := createDefaultConfig().(*Config)
	cfg.Endpoint, cfg.Token, cfg.Entities, cfg.EntityAttributes = "ws"+strings.TrimPrefix(srv.URL, "http"), "secret", true, true
	cfg.ExcludeEntities = []string{"sensor.ignorado*"}
	r := newStatsReceiver(receivertest.NewNopSettings(componentType), cfg, new(consumertest.MetricsSink))
	md, err := r.scrape(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]pmetric.Metric{}
	ms := md.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics()
	for i := 0; i < ms.Len(); i++ {
		got[ms.At(i).Name()] = ms.At(i)
	}
	temp, ok := got["homeassistant.sensor.temperature"]
	if !ok || temp.Unit() != "°C" || temp.Gauge().DataPoints().At(0).DoubleValue() != 21.5 {
		t.Fatalf("temperature metric missing or wrong: %v", got)
	}
	a := temp.Gauge().DataPoints().At(0).Attributes()
	for k, want := range map[string]string{"homeassistant.area.name": "Sala", "homeassistant.floor.name": "Rés-do-chão",
		"homeassistant.device.manufacturer": "Aqara", "homeassistant.entity.platform": "zha",
		"homeassistant.device.id": "d1", "homeassistant.device.mac": "aa:bb:cc:dd:ee:01", "homeassistant.device.ip": "192.168.1.20"} {
		if v, _ := a.Get(k); v.Str() != want {
			t.Errorf("%s = %q, want %q", k, v.Str(), want)
		}
	}
	if v := got["homeassistant.switch.on"].Gauge().DataPoints().At(0).DoubleValue(); v != 1 {
		t.Errorf("switch on = %v", v)
	}
	// A device without a mac connection takes the MAC and IP of its tracker entity.
	sw := got["homeassistant.switch.on"].Gauge().DataPoints().At(0).Attributes()
	for k, want := range map[string]string{"homeassistant.device.id": "d2", "homeassistant.device.mac": "aa:bb:cc:dd:ee:02",
		"homeassistant.device.ip": "192.168.1.21"} {
		if v, _ := sw.Get(k); v.Str() != want {
			t.Errorf("switch %s = %q, want %q", k, v.Str(), want)
		}
	}
	avail := got["homeassistant.entity.available"].Gauge().DataPoints()
	if avail.Len() != 10 { // the excluded entity is left out
		t.Errorf("available points: %d", avail.Len())
	}
	if _, ok := got["homeassistant.sensor.power"]; ok {
		t.Error("unavailable sensor must not produce a value")
	}
	if m, ok := got["homeassistant.climate.attribute.current_temperature"]; !ok || m.Gauge().DataPoints().At(0).DoubleValue() != 21.5 {
		t.Error("numeric attribute current_temperature missing")
	}
	for _, static := range []string{"homeassistant.climate.attribute.min_temp", "homeassistant.climate.attribute.max",
		"homeassistant.climate.attribute.supported_features", "homeassistant.person.attribute.latitude",
		"homeassistant.person.attribute.vertical_accuracy"} {
		if _, ok := got[static]; ok {
			t.Errorf("static attribute %s must be skipped", static)
		}
	}
	states := map[string]string{}
	sp := got["homeassistant.entity.state"].Gauge().DataPoints()
	for i := 0; i < sp.Len(); i++ {
		id, _ := sp.At(i).Attributes().Get("homeassistant.entity.id")
		st, _ := sp.At(i).Attributes().Get("homeassistant.entity.state")
		states[id.Str()] = st.Str()
	}
	if states["climate.sala"] != "heat" || states["sensor.texto"] != "abc" || states["person.ana"] != "not_home" ||
		states["device_tracker.termometro"] != "home" || len(states) != 5 {
		t.Errorf("text states: %v", states)
	}
	if v := got["homeassistant.core.up"].Gauge().DataPoints().At(0).DoubleValue(); v != 1 {
		t.Errorf("core.up = %v", v)
	}
	if v := got["homeassistant.entity.last_updated"].Gauge().DataPoints().At(0).DoubleValue(); v != 1795600800 {
		t.Errorf("last_updated = %v", v)
	}

	// Core down: the scrape still reports core.up = 0.
	srv.Close()
	md, err = r.scrape(context.Background())
	if err == nil {
		t.Fatal("want an error with Core down")
	}
	m := md.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().At(0)
	if m.Name() != "homeassistant.core.up" || m.Gauge().DataPoints().At(0).DoubleValue() != 0 {
		t.Errorf("Core down: %s = %v", m.Name(), m.Gauge().DataPoints().At(0).DoubleValue())
	}
}

func TestEventsReceiver(t *testing.T) {
	srv := fakeHA(t, &runList{})
	defer srv.Close()
	cfg := createDefaultConfig().(*Config)
	cfg.Endpoint, cfg.Token = "ws"+strings.TrimPrefix(srv.URL, "http"), "secret"
	sink := new(consumertest.LogsSink)
	r := newEventsReceiver(receivertest.NewNopSettings(componentType), cfg, sink)
	if err := r.Start(context.Background(), componenttest.NewNopHost()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Shutdown(context.Background()) }()
	deadline := time.Now().Add(2 * time.Second)
	for sink.LogRecordCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := sink.LogRecordCount(); n != 1 { // state_changed is excluded by default
		t.Fatalf("want 1 record, got %d", n)
	}
	lr := sink.AllLogs()[0].ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0)
	if v, _ := sink.AllLogs()[0].ResourceLogs().At(0).Resource().Attributes().Get("container.name"); v.Str() != "homeassistant" {
		t.Errorf("event resource container.name = %q", v.Str())
	}
	if lr.Body().Type() != pcommon.ValueTypeEmpty {
		t.Error("events carry no body")
	}
	if lr.EventName() != "homeassistant.call_service" || lr.TraceID() != traceIDFor("01KAV3RQ5Y2G3H4J5K6M7N8P9Q", "") {
		t.Errorf("event %q trace %s: want call_service in the run's trace", lr.EventName(), lr.TraceID())
	}
	if v, _ := lr.Attributes().Get("homeassistant.event.data.service_data"); v.Str() != `{"entity_id":"switch.bomba"}` {
		t.Errorf("service_data = %q", v.Str())
	}
	if v, _ := lr.Attributes().Get("user.id"); v.Str() != "u1" {
		t.Errorf("user.id = %q", v.Str())
	}
}
