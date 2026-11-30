package codemode

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"

	"go.starlark.net/starlark"
)

const maxJSONNestingDepth = 64

// starlarkToJSON deterministically encodes a Starlark value into compact JSON.
// Map keys are sorted lexicographically by encoding/json.
func starlarkToJSON(v starlark.Value) ([]byte, error) {
	seen := make(map[any]bool)
	goVal, err := starlarkToGo(v, 0, seen)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(goVal)
	if err != nil {
		return nil, fmt.Errorf("encode JSON: %w", err)
	}
	return encoded, nil
}

func starlarkToGo(v starlark.Value, depth int, seen map[any]bool) (any, error) {
	if depth > maxJSONNestingDepth {
		return nil, fmt.Errorf("JSON nesting depth exceeded maximum of %d", maxJSONNestingDepth)
	}
	if v == nil || v == starlark.None {
		return nil, nil
	}
	switch x := v.(type) {
	case starlark.Bool:
		return bool(x), nil
	case starlark.Int:
		if i64, ok := x.Int64(); ok {
			return i64, nil
		}
		if u64, ok := x.Uint64(); ok {
			return u64, nil
		}
		return json.Number(x.String()), nil
	case starlark.Float:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("cannot serialize non-finite float %v to JSON", f)
		}
		return f, nil
	case starlark.String:
		return string(x), nil
	case *starlark.List:
		if seen[x] {
			return nil, fmt.Errorf("circular reference detected in list")
		}
		seen[x] = true
		defer delete(seen, x)

		out := make([]any, x.Len())
		for i := 0; i < x.Len(); i++ {
			elem, err := starlarkToGo(x.Index(i), depth+1, seen)
			if err != nil {
				return nil, err
			}
			out[i] = elem
		}
		return out, nil
	case starlark.Tuple:
		out := make([]any, len(x))
		for i := 0; i < len(x); i++ {
			elem, err := starlarkToGo(x[i], depth+1, seen)
			if err != nil {
				return nil, err
			}
			out[i] = elem
		}
		return out, nil
	case *starlark.Dict:
		if seen[x] {
			return nil, fmt.Errorf("circular reference detected in dict")
		}
		seen[x] = true
		defer delete(seen, x)

		out := make(map[string]any, x.Len())
		for _, item := range x.Items() {
			keyStr, ok := item[0].(starlark.String)
			if !ok {
				return nil, fmt.Errorf("JSON object keys must be strings, got %s", item[0].Type())
			}
			val, err := starlarkToGo(item[1], depth+1, seen)
			if err != nil {
				return nil, err
			}
			out[string(keyStr)] = val
		}
		return out, nil
	default:
		return nil, fmt.Errorf("value of type %s is not JSON-serializable", v.Type())
	}
}

func decodeToolOutput(out ToolOutput) (starlark.Value, error) {
	trimmed := strings.TrimSpace(out.Content)
	if trimmed == "" {
		return starlark.String(""), nil
	}

	tryJSON := strings.HasPrefix(trimmed, "{") ||
		strings.HasPrefix(trimmed, "[") ||
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(out.ContentType)), "application/json")

	if tryJSON && json.Valid([]byte(trimmed)) {
		dec := json.NewDecoder(bytes.NewReader([]byte(trimmed)))
		dec.UseNumber()
		var parsed any
		if err := dec.Decode(&parsed); err == nil {
			val, convErr := goToStarlark(parsed)
			if convErr == nil {
				return val, nil
			}
		}
	}
	return starlark.String(out.Content), nil
}

func goToStarlark(v any) (starlark.Value, error) {
	switch x := v.(type) {
	case nil:
		return starlark.None, nil
	case bool:
		return starlark.Bool(x), nil
	case string:
		return starlark.String(x), nil
	case json.Number:
		s := x.String()
		if !strings.ContainsAny(s, ".eE") {
			if i64, err := strconv.ParseInt(s, 10, 64); err == nil {
				return starlark.MakeInt64(i64), nil
			}
			if bi, ok := new(big.Int).SetString(s, 10); ok {
				return starlark.MakeBigInt(bi), nil
			}
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil, fmt.Errorf("parse JSON number %q: %w", s, err)
		}
		return starlark.Float(f), nil
	case float64:
		return starlark.Float(x), nil
	case int64:
		return starlark.MakeInt64(x), nil
	case int:
		return starlark.MakeInt(x), nil
	case []any:
		elems := make([]starlark.Value, len(x))
		for i, item := range x {
			sv, err := goToStarlark(item)
			if err != nil {
				return nil, err
			}
			elems[i] = sv
		}
		return starlark.NewList(elems), nil
	case map[string]any:
		dict := starlark.NewDict(len(x))
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			sv, err := goToStarlark(x[k])
			if err != nil {
				return nil, err
			}
			if err := dict.SetKey(starlark.String(k), sv); err != nil {
				return nil, err
			}
		}
		return dict, nil
	default:
		return nil, fmt.Errorf("unsupported Go value type %T", v)
	}
}

func extractCallArgsJSON(fnName string, args starlark.Tuple, kwargs []starlark.Tuple) (json.RawMessage, error) {
	merged := make(map[string]any, len(kwargs))
	seen := make(map[any]bool)

	switch len(args) {
	case 0:
	case 1:
		dict, ok := args[0].(*starlark.Dict)
		if !ok {
			return nil, fmt.Errorf("%s: positional argument must be a dict (or pass keyword arguments), got %s", fnName, args[0].Type())
		}
		for _, item := range dict.Items() {
			k, ok := item[0].(starlark.String)
			if !ok {
				return nil, fmt.Errorf("%s: argument keys must be strings, got %s", fnName, item[0].Type())
			}
			val, err := starlarkToGo(item[1], 1, seen)
			if err != nil {
				return nil, fmt.Errorf("%s: argument %q: %w", fnName, string(k), err)
			}
			merged[string(k)] = val
		}
	default:
		return nil, fmt.Errorf("%s: expected keyword arguments or a single dict argument, got %d positional arguments", fnName, len(args))
	}

	for _, kw := range kwargs {
		k, ok := kw[0].(starlark.String)
		if !ok {
			return nil, fmt.Errorf("%s: keyword name must be a string, got %s", fnName, kw[0].Type())
		}
		val, err := starlarkToGo(kw[1], 1, seen)
		if err != nil {
			return nil, fmt.Errorf("%s: argument %q: %w", fnName, string(k), err)
		}
		merged[string(k)] = val
	}

	encoded, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("%s: encode arguments: %w", fnName, err)
	}
	return json.RawMessage(encoded), nil
}
