package trigger

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
)

type celKind string

const (
	celKindMatch      celKind = "match"
	celKindInput      celKind = "input"
	celKindDedupeKey  celKind = "dedupe_key"
	celKindRouteWhen  celKind = "route_when"
	celKindMetricCond celKind = "metric_condition"
	celKindHTTPFilter celKind = "http_filter"
)

// CELEvaluator compiles, caches and evaluates CEL expressions for webhook
// matching, input transforms, dedupe keys, post-run routes, metric conditions
// and HTTP poll filters.
type CELEvaluator struct {
	eventEnv      *cel.Env
	dedupeEnv     *cel.Env
	routeEnv      *cel.Env
	metricEnv     *cel.Env
	httpFilterEnv *cel.Env

	mu    sync.RWMutex
	cache map[string]cel.Program
}

// NewCELEvaluator initializes CEL environments for faber trigger and route rules.
func NewCELEvaluator() (*CELEvaluator, error) {
	eventEnv, err := cel.NewEnv(
		cel.Variable("event", cel.DynType),
		cel.Variable("object", cel.DynType),
		cel.Variable("headers", cel.MapType(cel.StringType, cel.StringType)),
		cel.Variable("pr", cel.DynType),
	)
	if err != nil {
		return nil, fmt.Errorf("trigger: init cel event env: %w", err)
	}

	dedupeEnv, err := cel.NewEnv(
		cel.Variable("input", cel.DynType),
	)
	if err != nil {
		return nil, fmt.Errorf("trigger: init cel dedupe env: %w", err)
	}

	routeEnv, err := cel.NewEnv(
		cel.Variable("output", cel.DynType),
		cel.Variable("status", cel.DynType),
	)
	if err != nil {
		return nil, fmt.Errorf("trigger: init cel route env: %w", err)
	}

	metricEnv, err := cel.NewEnv(
		cel.CrossTypeNumericComparisons(true),
		cel.Variable("value", cel.DoubleType),
		cel.Variable("series", cel.ListType(cel.DynType)),
		cel.Variable("count", cel.IntType),
	)
	if err != nil {
		return nil, fmt.Errorf("trigger: init cel metric env: %w", err)
	}

	httpFilterEnv, err := cel.NewEnv(
		cel.CrossTypeNumericComparisons(true),
		cel.Variable("item", cel.DynType),
		cel.Variable("event", cel.DynType),
		cel.Variable("payload", cel.DynType),
	)
	if err != nil {
		return nil, fmt.Errorf("trigger: init cel http filter env: %w", err)
	}

	return &CELEvaluator{
		eventEnv:      eventEnv,
		dedupeEnv:     dedupeEnv,
		routeEnv:      routeEnv,
		metricEnv:     metricEnv,
		httpFilterEnv: httpFilterEnv,
		cache:         make(map[string]cel.Program),
	}, nil
}

// ValidateMatch compiles a trigger match expression to verify syntax and types.
func (e *CELEvaluator) ValidateMatch(expr string) error {
	if strings.TrimSpace(expr) == "" {
		return nil
	}
	_, err := e.program(celKindMatch, expr)
	return err
}

// ValidateInput compiles a trigger input transform expression.
func (e *CELEvaluator) ValidateInput(expr string) error {
	if strings.TrimSpace(expr) == "" {
		return nil
	}
	_, err := e.program(celKindInput, expr)
	return err
}

// ValidateDedupeKey compiles a policy dedupeKey expression.
func (e *CELEvaluator) ValidateDedupeKey(expr string) error {
	if strings.TrimSpace(expr) == "" {
		return nil
	}
	_, err := e.program(celKindDedupeKey, expr)
	return err
}

// ValidateRouteWhen compiles a post-run route condition expression.
func (e *CELEvaluator) ValidateRouteWhen(expr string) error {
	if strings.TrimSpace(expr) == "" {
		return errors.New("trigger: route when expression is required")
	}
	_, err := e.program(celKindRouteWhen, expr)
	return err
}

// ValidateMetricCondition compiles a metricQuery CEL threshold expression.
func (e *CELEvaluator) ValidateMetricCondition(expr string) error {
	if strings.TrimSpace(expr) == "" {
		return errors.New("trigger: metric condition expression is required")
	}
	_, err := e.program(celKindMetricCond, expr)
	return err
}

// ValidateHTTPFilter compiles an httpPoll CEL filter expression.
func (e *CELEvaluator) ValidateHTTPFilter(expr string) error {
	if strings.TrimSpace(expr) == "" {
		return nil
	}
	_, err := e.program(celKindHTTPFilter, expr)
	return err
}

// EvalMatch evaluates a boolean trigger match expression against an incoming event.
func (e *CELEvaluator) EvalMatch(expr string, event map[string]any, headers map[string]string) (bool, error) {
	if strings.TrimSpace(expr) == "" {
		return true, nil
	}
	prg, err := e.program(celKindMatch, expr)
	if err != nil {
		return false, err
	}
	if event == nil {
		event = map[string]any{}
	}
	if headers == nil {
		headers = map[string]string{}
	}
	val, _, err := prg.Eval(eventCELBindings(event, headers))
	if err != nil {
		return false, fmt.Errorf("trigger: eval match cel: %w", err)
	}
	b, ok := val.Value().(bool)
	if !ok {
		return false, fmt.Errorf("trigger: match cel returned %T, want bool", val.Value())
	}
	return b, nil
}

// EvalInput evaluates a trigger input transform expression and returns canonical JSON.
func (e *CELEvaluator) EvalInput(expr string, event map[string]any, headers map[string]string) (json.RawMessage, error) {
	if event == nil {
		event = map[string]any{}
	}
	if strings.TrimSpace(expr) == "" {
		raw, err := json.Marshal(event)
		if err != nil {
			return nil, fmt.Errorf("trigger: marshal event input: %w", err)
		}
		return json.RawMessage(raw), nil
	}
	prg, err := e.program(celKindInput, expr)
	if err != nil {
		return nil, err
	}
	if headers == nil {
		headers = map[string]string{}
	}
	val, _, err := prg.Eval(eventCELBindings(event, headers))
	if err != nil {
		return nil, fmt.Errorf("trigger: eval input cel: %w", err)
	}
	native := celValToGo(val)
	raw, err := json.Marshal(native)
	if err != nil {
		return nil, fmt.Errorf("trigger: marshal transformed input: %w", err)
	}
	return json.RawMessage(raw), nil
}

func eventCELBindings(event map[string]any, headers map[string]string) map[string]any {
	return map[string]any{
		"event":   event,
		"object":  event["object"],
		"headers": headers,
		"pr":      prContextFromEvent(event),
	}
}

func prContextFromEvent(event map[string]any) map[string]any {
	if event != nil {
		if prMap, ok := event["pr"].(map[string]any); ok && prMap != nil {
			return prMap
		}
	}
	return map[string]any{}
}

// EvalDedupeKey evaluates a policy dedupeKey expression against the run input map.
func (e *CELEvaluator) EvalDedupeKey(expr string, input map[string]any) (string, error) {
	if strings.TrimSpace(expr) == "" {
		return "", nil
	}
	prg, err := e.program(celKindDedupeKey, expr)
	if err != nil {
		return "", err
	}
	if input == nil {
		input = map[string]any{}
	}
	val, _, err := prg.Eval(map[string]any{
		"input": input,
	})
	if err != nil {
		return "", fmt.Errorf("trigger: eval dedupeKey cel: %w", err)
	}
	s, ok := val.Value().(string)
	if !ok {
		return "", fmt.Errorf("trigger: dedupeKey cel returned %T, want string", val.Value())
	}
	return strings.TrimSpace(s), nil
}

// DefaultDedupeKey derives a clean default deduplication key when a
// MaintenancePolicy omits spec.policy.dedupeKey. When input contains Kubernetes
// resource coordinates (kind and name, plus optional namespace), it returns
// "kind/namespace/name" (or "kind/name" for cluster-scoped resources).
// Otherwise it falls back to policyName.
func DefaultDedupeKey(policyName string, input map[string]any) string {
	kind := inputStringField(input, "kind")
	name := inputStringField(input, "name")
	if kind != "" && name != "" {
		if ns := inputStringField(input, "namespace"); ns != "" {
			return kind + "/" + ns + "/" + name
		}
		return kind + "/" + name
	}
	return strings.TrimSpace(policyName)
}

func inputStringField(input map[string]any, key string) string {
	if input == nil {
		return ""
	}
	v, ok := input[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}

// EvalRouteWhen evaluates a post-run route condition against status.output.
func (e *CELEvaluator) EvalRouteWhen(expr string, output map[string]any) (bool, error) {
	if strings.TrimSpace(expr) == "" {
		return false, errors.New("trigger: route when expression is empty")
	}
	prg, err := e.program(celKindRouteWhen, expr)
	if err != nil {
		return false, err
	}
	if output == nil {
		output = map[string]any{}
	}
	val, _, err := prg.Eval(map[string]any{
		"output": output,
		"status": map[string]any{"output": output},
	})
	if err != nil {
		return false, fmt.Errorf("trigger: eval route when cel: %w", err)
	}
	b, ok := val.Value().(bool)
	if !ok {
		return false, fmt.Errorf("trigger: route when cel returned %T, want bool", val.Value())
	}
	return b, nil
}

// EvalMetricCondition evaluates a boolean CEL condition against PromQL results.
func (e *CELEvaluator) EvalMetricCondition(expr string, value float64, series []map[string]any, count int64) (bool, error) {
	if strings.TrimSpace(expr) == "" {
		return false, errors.New("trigger: metric condition expression is empty")
	}
	prg, err := e.program(celKindMetricCond, expr)
	if err != nil {
		return false, err
	}
	rawSeries := make([]any, len(series))
	for i := range series {
		rawSeries[i] = series[i]
	}
	val, _, err := prg.Eval(map[string]any{
		"value":  value,
		"series": rawSeries,
		"count":  count,
	})
	if err != nil {
		return false, fmt.Errorf("trigger: eval metric condition cel: %w", err)
	}
	b, ok := val.Value().(bool)
	if !ok {
		return false, fmt.Errorf("trigger: metric condition cel returned %T, want bool", val.Value())
	}
	return b, nil
}

// EvalHTTPFilter evaluates a boolean CEL filter expression against an HTTP poll item.
func (e *CELEvaluator) EvalHTTPFilter(expr string, item any, payload any) (bool, error) {
	if strings.TrimSpace(expr) == "" {
		return true, nil
	}
	prg, err := e.program(celKindHTTPFilter, expr)
	if err != nil {
		return false, err
	}
	if item == nil {
		item = map[string]any{}
	}
	if payload == nil {
		payload = map[string]any{}
	}
	val, _, err := prg.Eval(map[string]any{
		"item":    item,
		"event":   item,
		"payload": payload,
	})
	if err != nil {
		return false, fmt.Errorf("trigger: eval http filter cel: %w", err)
	}
	b, ok := val.Value().(bool)
	if !ok {
		return false, fmt.Errorf("trigger: http filter cel returned %T, want bool", val.Value())
	}
	return b, nil
}

func (e *CELEvaluator) program(kind celKind, expr string) (cel.Program, error) {
	key := string(kind) + ":" + expr
	e.mu.RLock()
	if prg, ok := e.cache[key]; ok {
		e.mu.RUnlock()
		return prg, nil
	}
	e.mu.RUnlock()

	var env *cel.Env
	switch kind {
	case celKindMatch, celKindInput:
		env = e.eventEnv
	case celKindDedupeKey:
		env = e.dedupeEnv
	case celKindRouteWhen:
		env = e.routeEnv
	case celKindMetricCond:
		env = e.metricEnv
	case celKindHTTPFilter:
		env = e.httpFilterEnv
	default:
		return nil, fmt.Errorf("trigger: unknown cel kind %q", kind)
	}

	ast, iss := env.Compile(expr)
	if iss.Err() != nil {
		return nil, fmt.Errorf("trigger: compile %s cel %q: %w", kind, expr, iss.Err())
	}
	prg, err := env.Program(ast)
	if err != nil {
		return nil, fmt.Errorf("trigger: build %s cel program: %w", kind, err)
	}

	e.mu.Lock()
	e.cache[key] = prg
	e.mu.Unlock()
	return prg, nil
}

func celValToGo(v any) any {
	if rv, ok := v.(ref.Val); ok {
		if mapper, ok := rv.(traits.Mapper); ok {
			out := make(map[string]any)
			it := mapper.Iterator()
			for it.HasNext().Value() == true {
				k := it.Next()
				val := mapper.Get(k)
				out[fmt.Sprint(celValToGo(k))] = celValToGo(val)
			}
			return out
		}
		if lister, ok := rv.(traits.Lister); ok {
			out := make([]any, 0)
			it := lister.Iterator()
			for it.HasNext().Value() == true {
				out = append(out, celValToGo(it.Next()))
			}
			return out
		}
		v = rv.Value()
	}

	switch typed := v.(type) {
	case map[ref.Val]ref.Val:
		out := make(map[string]any, len(typed))
		for k, val := range typed {
			out[fmt.Sprint(celValToGo(k))] = celValToGo(val)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, val := range typed {
			out[k] = celValToGo(val)
		}
		return out
	case []ref.Val:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = celValToGo(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = celValToGo(item)
		}
		return out
	default:
		return v
	}
}
