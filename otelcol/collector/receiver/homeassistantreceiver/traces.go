package homeassistantreceiver

import (
	"crypto/sha256"
	"math"
	"math/big"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"
)

// traceSummary is one entry of the trace/list WebSocket command.
type traceSummary struct {
	Domain string `json:"domain"`
	ItemID string `json:"item_id"`
	RunID  string `json:"run_id"`
	State  string `json:"state"`
}

// traceDetail is the trace/get WebSocket result (homeassistant/components/trace).
type traceDetail struct {
	Domain          string `json:"domain"`
	ItemID          string `json:"item_id"`
	RunID           string `json:"run_id"`
	State           string `json:"state"`
	ScriptExecution string `json:"script_execution"`
	Error           string `json:"error"`
	Trigger         string `json:"trigger"`
	LastStep        string `json:"last_step"`
	Timestamp       struct {
		Start  time.Time `json:"start"`
		Finish time.Time `json:"finish"`
	} `json:"timestamp"`
	Context struct {
		ID       string `json:"id"`
		ParentID string `json:"parent_id"`
		UserID   string `json:"user_id"`
	} `json:"context"`
	// The automation/script config at the time of the run; steps resolve their alias here.
	Config map[string]any         `json:"config"`
	Trace  map[string][]traceStep `json:"trace"`

	// ChildContexts maps the run id of each script/automation a step started to that run's
	// context id, so the step can link to the child's trace (filled by the receiver).
	ChildContexts map[string]string `json:"-"`
}

type traceStep struct {
	Path      string         `json:"path"`
	Timestamp time.Time      `json:"timestamp"`
	Error     string         `json:"error"`
	Result    map[string]any `json:"result"`
	Variables map[string]any `json:"changed_variables"`
	ChildID   *struct {
		Domain string `json:"domain"`
		ItemID string `json:"item_id"`
		RunID  string `json:"run_id"`
	} `json:"child_id"`
}

// toTraces maps one finished run to a root span plus one child span per step.
// Home Assistant records only when each step starts, so a step ends when the
// next one starts (or when the run finishes).
func toTraces(d traceDetail, opts stepOptions) ptrace.Traces {
	td := ptrace.NewTraces()
	rs := td.ResourceSpans().AppendEmpty()
	rs.Resource().Attributes().PutStr("container.name", "homeassistant") // runs happen in Core
	ss := rs.ScopeSpans().AppendEmpty()
	ss.Scope().SetName(scopeName)

	start, finish := d.Timestamp.Start, d.Timestamp.Finish
	if finish.Before(start) {
		finish = start
	}
	traceID := traceIDFor(d.Context.ID, d.RunID)

	root := ss.Spans().AppendEmpty()
	root.SetTraceID(traceID)
	root.SetSpanID(spanIDFor(d.RunID, "root"))
	alias, _ := d.Config["alias"].(string)
	name := d.ItemID
	if alias != "" {
		name = alias
	}
	root.SetName(d.Domain + " " + name)
	root.SetKind(ptrace.SpanKindInternal)
	root.SetStartTimestamp(pcommon.NewTimestampFromTime(start))
	root.SetEndTimestamp(pcommon.NewTimestampFromTime(finish))
	a := root.Attributes()
	a.PutStr(AttrHomeassistantDomain, d.Domain)
	a.PutStr(AttrHomeassistantItemId, d.ItemID)
	a.PutStr(AttrHomeassistantRunId, d.RunID)
	putIf(a, AttrHomeassistantAlias, alias)
	putIf(a, AttrHomeassistantTrigger, d.Trigger)
	putIf(a, AttrHomeassistantLastStep, d.LastStep)
	putIf(a, AttrHomeassistantScriptExecution, d.ScriptExecution)
	putIf(a, AttrHomeassistantContextId, d.Context.ID)
	putIf(a, AttrHomeassistantContextParentId, d.Context.ParentID)
	putIf(a, "user.id", d.Context.UserID) // semconv user.id
	if d.Error != "" {
		root.Status().SetCode(ptrace.StatusCodeError)
		root.Status().SetMessage(d.Error)
		root.Attributes().PutStr("error.type", "_OTHER") // semconv: no error class from HA
	}

	var steps []traceStep
	for _, s := range d.Trace {
		steps = append(steps, s...)
	}
	sort.SliceStable(steps, func(i, j int) bool {
		if steps[i].Timestamp.Equal(steps[j].Timestamp) {
			return steps[i].Path < steps[j].Path
		}
		return steps[i].Timestamp.Before(steps[j].Timestamp)
	})
	// Steps nest by path: "action/1/if/condition/0" goes under the latest "action/1/if" or
	// "action/1" step. A step ends when the next step outside its subtree starts.
	latest := map[string]pcommon.SpanID{}
	for i, s := range steps {
		end := finish
		for _, n := range steps[i+1:] {
			if !strings.HasPrefix(n.Path, s.Path+"/") {
				if n.Timestamp.After(s.Timestamp) {
					end = n.Timestamp
				}
				break
			}
		}
		if end.Before(s.Timestamp) {
			end = s.Timestamp
		}
		parent := root.SpanID()
		for p := s.Path; strings.Contains(p, "/"); {
			p = p[:strings.LastIndex(p, "/")]
			if id, ok := latest[p]; ok {
				parent = id
				break
			}
		}
		sp := ss.Spans().AppendEmpty()
		sp.SetTraceID(traceID)
		sp.SetSpanID(spanIDFor(d.RunID, s.Path+"#"+s.Timestamp.Format(time.RFC3339Nano)))
		latest[s.Path] = sp.SpanID()
		sp.SetParentSpanID(parent)
		sp.SetName(stepName(s.Path, d.Config))
		sp.SetKind(ptrace.SpanKindInternal)
		sp.SetStartTimestamp(pcommon.NewTimestampFromTime(s.Timestamp))
		sp.SetEndTimestamp(pcommon.NewTimestampFromTime(end))
		sp.Attributes().PutStr(AttrHomeassistantStepPath, s.Path)
		f := flattener{opts: opts, attrs: sp.Attributes()}
		f.putAll(AttrHomeassistantStepResult, s.Result, nil)
		f.putAll(AttrHomeassistantStepVariables, s.Variables, skipVariables)
		if f.truncated {
			sp.Attributes().PutBool(AttrHomeassistantStepTruncated, true)
		}
		if s.ChildID != nil {
			sp.Attributes().PutStr(AttrHomeassistantStepChild, s.ChildID.Domain+"."+s.ChildID.ItemID+"/"+s.ChildID.RunID)
			if ctxID, ok := d.ChildContexts[s.ChildID.RunID]; ok {
				l := sp.Links().AppendEmpty()
				l.SetTraceID(traceIDFor(ctxID, s.ChildID.RunID))
				l.SetSpanID(spanIDFor(s.ChildID.RunID, "root"))
			}
		}
		if s.Error != "" {
			sp.Status().SetCode(ptrace.StatusCodeError)
			sp.Status().SetMessage(s.Error)
			sp.Attributes().PutStr("error.type", "_OTHER")
		}
	}
	return td
}

// Limits on the step details written to one span, well inside the 128 attributes per span
// that OpenTelemetry SDKs (and Dynatrace) expect.
const (
	maxStepAttrs    = 64   // result and variable attributes per step span
	maxStepDepth    = 5    // nesting levels below homeassistant.step.result/variables
	maxStepValueLen = 1024 // characters per string value
	redacted        = "[redacted]"
)

// skipVariables are changed variables left out of step spans: `this` is a full copy of the
// automation's own state on every run, and `context` is already on the root span.
var skipVariables = []string{"this", "context"}

// stepOptions says how much of a step's result and changed variables becomes attributes.
type stepOptions struct {
	// Nested writes nested values (service call params, the trigger object) as dotted keys;
	// without it only top-level scalars are kept.
	Nested bool
	// Redact are key glob patterns (case-insensitive) whose values are replaced by [redacted].
	Redact []string
}

// flattener writes a step's result or changed variables as <prefix>.<key>[.<key>...]
// attributes: scalars keep their type, lists of scalars become arrays, maps and other lists
// nest by key or index. It stops at maxStepAttrs / maxStepDepth and notes that it did.
type flattener struct {
	opts      stepOptions
	attrs     pcommon.Map
	n         int
	truncated bool
}

func (f *flattener) putAll(prefix string, values map[string]any, skip []string) {
	for _, k := range sortedKeys(values) {
		if contains(skip, k) {
			continue
		}
		f.put(prefix+"."+k, k, values[k], 1)
	}
}

func (f *flattener) put(key, name string, v any, depth int) {
	if v == nil {
		return
	}
	if f.redacted(name) {
		f.putValue(key, redacted)
		return
	}
	switch v := v.(type) {
	case map[string]any:
		if !f.opts.Nested {
			return
		}
		if depth >= maxStepDepth {
			f.truncated = true
			return
		}
		for _, k := range sortedKeys(v) {
			f.put(key+"."+k, k, v[k], depth+1)
		}
	case []any:
		if !f.opts.Nested || len(v) == 0 {
			return
		}
		if scalars(v) {
			f.putValue(key, v)
			return
		}
		if depth >= maxStepDepth {
			f.truncated = true
			return
		}
		for i, e := range v {
			f.put(key+"."+strconv.Itoa(i), name, e, depth+1)
		}
	default:
		f.putValue(key, v)
	}
}

// putValue writes one scalar or a list of scalars, counting it against maxStepAttrs.
func (f *flattener) putValue(key string, v any) {
	if f.n >= maxStepAttrs {
		f.truncated = true
		return
	}
	switch v := v.(type) {
	case bool:
		f.attrs.PutBool(key, v)
	case float64:
		putNumber(f.attrs, key, v)
	case string:
		f.attrs.PutStr(key, f.clip(v))
	case []any:
		// OTLP arrays hold one type; mixed lists are written as strings.
		kind, ints := "", true
		for _, e := range v {
			if t := typeName(e); kind == "" || kind == t {
				kind = t
			} else {
				kind = "string"
			}
			if n, ok := e.(float64); ok && !isInt(n) {
				ints = false
			}
		}
		s := f.attrs.PutEmptySlice(key)
		for _, e := range v {
			switch {
			case kind == "bool":
				s.AppendEmpty().SetBool(e.(bool))
			case kind == "number" && ints:
				s.AppendEmpty().SetInt(int64(e.(float64)))
			case kind == "number":
				s.AppendEmpty().SetDouble(e.(float64))
			default:
				s.AppendEmpty().SetStr(f.clip(scalarString(e)))
			}
		}
	default:
		return
	}
	f.n++
}

func (f *flattener) clip(s string) string {
	if len(s) <= maxStepValueLen {
		return s
	}
	f.truncated = true
	cut := maxStepValueLen
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func (f *flattener) redacted(name string) bool {
	name = strings.ToLower(name)
	for _, p := range f.opts.Redact {
		if ok, _ := path.Match(strings.ToLower(p), name); ok {
			return true
		}
	}
	return false
}

// putNumber writes whole numbers (a transition of 3, a button serial) as integers and the
// rest as doubles; JSON gives Go only float64.
func putNumber(m pcommon.Map, k string, v float64) {
	if isInt(v) {
		m.PutInt(k, int64(v))
		return
	}
	m.PutDouble(k, v)
}

func isInt(v float64) bool {
	return v == math.Trunc(v) && math.Abs(v) < 1<<53
}

func scalars(v []any) bool {
	for _, e := range v {
		switch e.(type) {
		case bool, float64, string:
		default:
			return false
		}
	}
	return true
}

func typeName(v any) string {
	switch v.(type) {
	case bool:
		return "bool"
	case float64:
		return "number"
	default:
		return "string"
	}
}

func scalarString(v any) string {
	switch v := v.(type) {
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case string:
		return v
	}
	return ""
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func contains(list []string, s string) bool {
	for _, e := range list {
		if e == s {
			return true
		}
	}
	return false
}

// stepName names a step after the last part of its path plus its index, and what it does
// when the config says: "action 2: Ligar resistência", "action 3: switch.turn_on",
// "condition 0: state", "if".
func stepName(path string, config map[string]any) string {
	segs := strings.Split(path, "/")
	kind, idx := path, ""
	for i := len(segs) - 1; i >= 0; i-- {
		if !isIndex(segs[i]) {
			kind = segs[i]
			if i+1 < len(segs) {
				idx = " " + segs[i+1]
			}
			break
		}
	}
	name := kind + idx
	found := lookup(config, segs)
	if v, ok := found.(string); ok && v != "" { // e.g. entity_id/0 of a condition
		return name + ": " + v
	}
	node, _ := found.(map[string]any)
	for _, k := range []string{"alias", "action", "service", "condition", "trigger", "platform"} {
		if v, ok := node[k].(string); ok && v != "" {
			return name + ": " + v
		}
	}
	// No alias: structural steps are named by their type ("action 0: choose").
	for _, k := range []string{"choose", "if", "repeat", "parallel", "sequence", "wait_template", "wait_for_trigger", "delay", "variables", "stop"} {
		if _, ok := node[k]; ok {
			return name + ": " + k
		}
	}
	return name
}

// lookup walks a step path through the run's config. Paths use singular keys ("action/1")
// where the config may use plural ones ("actions"); a name segment over a list
// ("if/condition/0", the list of if-conditions) is only a label and is skipped.
func lookup(node any, segs []string) any {
	for _, s := range segs {
		switch n := node.(type) {
		case map[string]any:
			v, ok := n[s]
			if !ok {
				v, ok = n[s+"s"]
			}
			if !ok {
				return nil
			}
			node = v
		case []any:
			if !isIndex(s) {
				continue
			}
			i, err := strconv.Atoi(s)
			if err != nil || i >= len(n) {
				return nil
			}
			node = n[i]
		case string: // a single value where HA accepts a list too: entity_id: x == [x]
			if s != "0" {
				return nil
			}
		default:
			return nil
		}
	}
	return node
}

func isIndex(s string) bool {
	_, err := strconv.Atoi(s)
	return err == nil
}

func putIf(m pcommon.Map, k, v string) {
	if v != "" {
		m.PutStr(k, v)
	}
}

// traceIDFor uses the Home Assistant context id (a ULID, 128 bits) so the
// trace id is stable and can be correlated; it falls back to a hash of the run id.
func traceIDFor(contextID, runID string) pcommon.TraceID {
	if b, ok := ulidBytes(contextID); ok {
		return pcommon.TraceID(b)
	}
	sum := sha256.Sum256([]byte(runID))
	var id pcommon.TraceID
	copy(id[:], sum[:16])
	return id
}

func spanIDFor(runID, key string) pcommon.SpanID {
	sum := sha256.Sum256([]byte(runID + "/" + key))
	var id pcommon.SpanID
	copy(id[:], sum[:8])
	return id
}

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

func ulidBytes(s string) ([16]byte, bool) {
	var out [16]byte
	if len(s) != 26 {
		return out, false
	}
	v := new(big.Int)
	for _, c := range strings.ToUpper(s) {
		i := strings.IndexRune(crockford, c)
		if i < 0 {
			return out, false
		}
		v.Lsh(v, 5).Or(v, big.NewInt(int64(i)))
	}
	if v.BitLen() > 128 || v.Sign() == 0 {
		return out, false
	}
	v.FillBytes(out[:])
	return out, true
}
