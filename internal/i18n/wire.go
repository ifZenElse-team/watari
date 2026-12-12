package i18n

import (
	"encoding/json"
	"fmt"
	"math"
	"time"
)

// Transport of messages between processes.
//
// An instance's /status, a controller replica's /v1/replica and similar
// responses carry human-readable texts. The reader of the final report may
// want another language than the process that produced the text, so next to
// a text field X such a response also carries X_code (the catalog key) and
// X_params (its parameters):
//
//	"problem": "tunnel is not up: …",
//	"problem_code": "upstream.problem.not_started",
//	"problem_params": {"error": {"code": "…", "params": {…}}}
//
// The reader re-renders the text with Decode in its own language. The plain
// text field stays for older readers and is the fallback when the code is
// missing (an older producer) or unknown to the reader (a newer producer).
//
// Parameter values on the wire: strings, numbers and booleans as is; a
// nested message as {"code": …, "params": {…}}; a Duration as
// {"duration_ms": …, "style": …}; a message without a key as a string. The
// error cause of an *Error is the parameter "_cause".

// WireMessage is the JSON form of a nested message.
type WireMessage struct {
	Code   string         `json:"code"`
	Params map[string]any `json:"params,omitempty"`
}

const causeParam = "_cause"

// Encode returns the code and parameters of m for transport. A message
// without a key (Plain) has no code: the reader uses the text field.
func Encode(m Message) (code string, params map[string]any) {
	if m.Key == "" {
		return "", nil
	}
	if m.Key == keyLocalizer {
		// A Localizer value that is not a message: no portable form.
		return "", nil
	}
	if len(m.Args) >= 2 {
		params = make(map[string]any, len(m.Args)/2)
		for i := 0; i+1 < len(m.Args); i += 2 {
			params[fmt.Sprint(m.Args[i])] = encodeValue(m.Args[i+1])
		}
	}
	return m.Key, params
}

// EncodeErr is Encode for an error: an *Error keeps its key, parameters and
// cause; any other error has no code.
func EncodeErr(err error) (code string, params map[string]any) {
	if err == nil {
		return "", nil
	}
	e, ok := err.(*Error)
	if !ok {
		return "", nil
	}
	code, params = Encode(e.Msg)
	if code == "" {
		return "", nil
	}
	if e.Err != nil {
		if params == nil {
			params = map[string]any{}
		}
		params[causeParam] = encodeValue(e.Err)
	}
	return code, params
}

func encodeValue(v any) any {
	switch x := v.(type) {
	case nil, string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32:
		return x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return fmt.Sprint(x)
		}
		return x
	case Message:
		if c, p := Encode(x); c != "" {
			return WireMessage{Code: c, Params: p}
		}
		return x.In(Default)
	case *Error:
		if c, p := EncodeErr(x); c != "" {
			return WireMessage{Code: c, Params: p}
		}
		return x.Error()
	case Duration:
		return map[string]any{"duration_ms": x.D.Milliseconds(), "style": int(x.Style)}
	case Number:
		return map[string]any{"number": int64(x)}
	case List:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = encodeValue(e)
		}
		return out
	case error:
		return x.Error()
	case fmt.Stringer:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}

// Decode rebuilds a message from its transported form. text is the plain
// text field sent alongside: it is used as is when there is no code, when
// the code is not in this binary's catalog (a newer producer, or an older
// one with a code since removed), or when the parameters do not fit the
// template (a producer of another version) — the same for a message nested
// in a parameter.
func Decode(code string, params map[string]any, text string) Message {
	if !fitsCode(code, params) {
		return Plain(text)
	}
	m := Message{Key: code, Raw: text}
	var cause any
	for k, v := range params {
		if k == causeParam {
			cause = v
			continue
		}
		m.Args = append(m.Args, k, decodeValue(v))
	}
	if cause != nil {
		return Message{Key: keyLocalizer, Args: []any{"value", &Error{Msg: m, Err: decodeCause(cause)}}, Raw: text}
	}
	return m
}

// fitsCode reports whether this binary can rebuild a transported message:
// the code is in the catalog, the parameters its template names are there,
// and so is every message nested in a parameter (rebuilt alone, a nested
// one with an unknown code would render as an empty piece of the text).
func fitsCode(code string, params map[string]any) bool {
	if code == "" || !Has(code) {
		return false
	}
	tpl, _ := Template(Default, code)
	for _, p := range Params(tpl) {
		if _, ok := params[p]; !ok {
			return false
		}
	}
	for _, v := range params {
		if !fitsValue(v) {
			return false
		}
	}
	return true
}

// fitsValue is fitsCode for a parameter value: a nested message (in either
// transported form, also inside a list) must fit; anything else does.
func fitsValue(v any) bool {
	switch x := v.(type) {
	case WireMessage:
		return fitsCode(x.Code, x.Params)
	case *WireMessage:
		return x == nil || fitsCode(x.Code, x.Params)
	case map[string]any:
		if c, ok := x["code"].(string); ok {
			p, _ := x["params"].(map[string]any)
			return fitsCode(c, p)
		}
	case []any:
		for _, e := range x {
			if !fitsValue(e) {
				return false
			}
		}
	}
	return true
}

// DecodeErr is Decode for an error field: the zero code and an empty text
// give nil.
func DecodeErr(code string, params map[string]any, text string) error {
	m := Decode(code, params, text)
	if m.IsZero() {
		return nil
	}
	return msgError{m}
}

type msgError struct{ m Message }

func (e msgError) Error() string          { return e.m.In(Default) }
func (e msgError) Localize(l Lang) string { return e.m.In(l) }

func decodeCause(v any) error {
	switch x := v.(type) {
	case string:
		return plainErr(x)
	case WireMessage:
		return msgError{Decode(x.Code, x.Params, "")}
	case *WireMessage:
		if x != nil {
			return msgError{Decode(x.Code, x.Params, "")}
		}
	case map[string]any:
		if c, ok := x["code"].(string); ok {
			p, _ := x["params"].(map[string]any)
			return msgError{Decode(c, p, "")}
		}
	}
	return plainErr(fmt.Sprint(v))
}

type plainErr string

func (e plainErr) Error() string { return string(e) }

// decodeValue turns a parameter value back into what renders. The value is
// either what JSON decoding gives (maps, float64) or exactly what
// encodeValue returned: codes and parameters are also kept in memory and
// decoded in the same process, without a trip through JSON (a recorded
// action, a planned change, the leader's own rollout), and there a nested
// message is still a WireMessage and the numbers are still integers.
func decodeValue(v any) any {
	switch x := v.(type) {
	case WireMessage:
		return Decode(x.Code, x.Params, "")
	case *WireMessage:
		if x == nil {
			return ""
		}
		return Decode(x.Code, x.Params, "")
	case map[string]any:
		if c, ok := x["code"].(string); ok {
			p, _ := x["params"].(map[string]any)
			return Decode(c, p, "")
		}
		if ms, ok := wireNumber(x["duration_ms"]); ok {
			st, _ := wireNumber(x["style"])
			return Duration{D: time.Duration(ms) * time.Millisecond, Style: DurationStyle(st)}
		}
		if n, ok := wireNumber(x["number"]); ok {
			return Number(n)
		}
		b, _ := json.Marshal(x)
		return string(b)
	case []any:
		out := make(List, len(x))
		for i, e := range x {
			out[i] = decodeValue(e)
		}
		return out
	case float64:
		if n, ok := toInt(x); ok {
			return n
		}
		return x
	default:
		return x
	}
}

// wireNumber reads an integer parameter in either form: float64 (after JSON)
// or the integer encodeValue wrote.
func wireNumber(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	}
	return toInt(v)
}
