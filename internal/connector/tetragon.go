package connector

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"
)

// TetragonGetEventsMethod is the standard Cilium Tetragon gRPC streaming RPC path.
const TetragonGetEventsMethod = "/tetragon.FineGuidanceSensors/GetEvents"

// TetragonPod captures Kubernetes pod metadata attached to a Tetragon kernel event.
type TetragonPod struct {
	Namespace    string            `json:"namespace,omitempty"`
	Name         string            `json:"name,omitempty"`
	Workload     string            `json:"workload,omitempty"`
	WorkloadKind string            `json:"workload_kind,omitempty"`
	PodLabels    map[string]string `json:"pod_labels,omitempty"`
	Container    *struct {
		Name  string `json:"name,omitempty"`
		Image *struct {
			Name string `json:"name,omitempty"`
		} `json:"image,omitempty"`
	} `json:"container,omitempty"`
}

// TetragonProcess captures process metadata reported by Tetragon.
type TetragonProcess struct {
	ExecID    string       `json:"exec_id,omitempty"`
	PID       uint32       `json:"pid,omitempty"`
	UID       uint32       `json:"uid,omitempty"`
	Binary    string       `json:"binary,omitempty"`
	Arguments string       `json:"arguments,omitempty"`
	CWD       string       `json:"cwd,omitempty"`
	Pod       *TetragonPod `json:"pod,omitempty"`
}

// TetragonProcessEvent models process_exec or process_exit payloads.
type TetragonProcessEvent struct {
	Process *TetragonProcess `json:"process,omitempty"`
	Parent  *TetragonProcess `json:"parent,omitempty"`
}

// TetragonPolicyEvent models process_kprobe, process_tracepoint, or process_lsm payloads.
type TetragonPolicyEvent struct {
	Process      *TetragonProcess `json:"process,omitempty"`
	Parent       *TetragonProcess `json:"parent,omitempty"`
	FunctionName string           `json:"function_name,omitempty"`
	Subsys       string           `json:"subsys,omitempty"`
	Event        string           `json:"event,omitempty"`
	PolicyName   string           `json:"policy_name,omitempty"`
	Action       string           `json:"action,omitempty"`
	Message      string           `json:"message,omitempty"`
}

// TetragonEvent models one Cilium Tetragon runtime security event.
type TetragonEvent struct {
	NodeName          string                `json:"node_name,omitempty"`
	Time              string                `json:"time,omitempty"`
	ProcessExec       *TetragonProcessEvent `json:"process_exec,omitempty"`
	ProcessExit       *TetragonProcessEvent `json:"process_exit,omitempty"`
	ProcessKprobe     *TetragonPolicyEvent  `json:"process_kprobe,omitempty"`
	ProcessTracepoint *TetragonPolicyEvent  `json:"process_tracepoint,omitempty"`
	ProcessLSM        *TetragonPolicyEvent  `json:"process_lsm,omitempty"`
}

// ParseTetragonEvents parses one JSON object, a JSON array, or NDJSON lines of
// Cilium Tetragon kernel runtime security events into normalized AlertEnvelopes.
func ParseTetragonEvents(body []byte) ([]AlertEnvelope, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, errors.New("connector: empty tetragon event payload")
	}

	var rawItems [][]byte
	switch trimmed[0] {
	case '[':
		var arr []json.RawMessage
		if err := json.Unmarshal(trimmed, &arr); err != nil {
			return nil, fmt.Errorf("connector: parse tetragon JSON array: %w", err)
		}
		for _, item := range arr {
			rawItems = append(rawItems, item)
		}
	case '{':
		// Support single JSON object or NDJSON stream.
		var single TetragonEvent
		if err := json.Unmarshal(trimmed, &single); err == nil {
			rawItems = append(rawItems, trimmed)
		} else {
			scanner := bufio.NewScanner(bytes.NewReader(trimmed))
			scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
			for scanner.Scan() {
				line := bytes.TrimSpace(scanner.Bytes())
				if len(line) == 0 {
					continue
				}
				rawItems = append(rawItems, append([]byte(nil), line...))
			}
			if scanErr := scanner.Err(); scanErr != nil {
				return nil, fmt.Errorf("connector: scan tetragon NDJSON: %w", scanErr)
			}
		}
	default:
		return nil, errors.New("connector: tetragon payload must be JSON object, array, or NDJSON")
	}

	if len(rawItems) == 0 {
		return nil, errors.New("connector: tetragon payload contains no events")
	}

	envelopes := make([]AlertEnvelope, 0, len(rawItems))
	for i, raw := range rawItems {
		var ev TetragonEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return nil, fmt.Errorf("connector: parse tetragon event[%d]: %w", i, err)
		}
		env, err := NormalizeTetragonEvent(ev, raw)
		if err != nil {
			return nil, fmt.Errorf("connector: tetragon event[%d]: %w", i, err)
		}
		envelopes = append(envelopes, env)
	}
	return envelopes, nil
}

// NormalizeTetragonEvent transforms a structured TetragonEvent into an AlertEnvelope.
func NormalizeTetragonEvent(ev TetragonEvent, raw []byte) (AlertEnvelope, error) {
	var (
		eventType    string
		proc         *TetragonProcess
		parent       *TetragonProcess
		policyName   string
		action       string
		functionName string
		message      string
	)

	switch {
	case ev.ProcessKprobe != nil:
		eventType = "process_kprobe"
		proc = ev.ProcessKprobe.Process
		parent = ev.ProcessKprobe.Parent
		policyName = ev.ProcessKprobe.PolicyName
		action = ev.ProcessKprobe.Action
		functionName = ev.ProcessKprobe.FunctionName
		message = ev.ProcessKprobe.Message
	case ev.ProcessLSM != nil:
		eventType = "process_lsm"
		proc = ev.ProcessLSM.Process
		parent = ev.ProcessLSM.Parent
		policyName = ev.ProcessLSM.PolicyName
		action = ev.ProcessLSM.Action
		functionName = ev.ProcessLSM.FunctionName
		message = ev.ProcessLSM.Message
	case ev.ProcessTracepoint != nil:
		eventType = "process_tracepoint"
		proc = ev.ProcessTracepoint.Process
		parent = ev.ProcessTracepoint.Parent
		policyName = ev.ProcessTracepoint.PolicyName
		action = ev.ProcessTracepoint.Action
		functionName = firstNonEmpty(ev.ProcessTracepoint.Event, ev.ProcessTracepoint.Subsys)
		message = ev.ProcessTracepoint.Message
	case ev.ProcessExec != nil:
		eventType = "process_exec"
		proc = ev.ProcessExec.Process
		parent = ev.ProcessExec.Parent
	case ev.ProcessExit != nil:
		eventType = "process_exit"
		proc = ev.ProcessExit.Process
		parent = ev.ProcessExit.Parent
	default:
		return AlertEnvelope{}, errors.New("unsupported or empty tetragon event type")
	}

	labels := map[string]string{
		"event_type": eventType,
	}
	annotations := map[string]string{}

	if ev.NodeName != "" {
		labels["node"] = strings.TrimSpace(ev.NodeName)
	}
	if policyName != "" {
		labels["policy"] = strings.TrimSpace(policyName)
	}
	if action != "" {
		labels["action"] = strings.TrimSpace(action)
	}
	if functionName != "" {
		annotations["function_name"] = strings.TrimSpace(functionName)
	}

	var binary, ns, workload, podName string
	if proc != nil {
		binary = strings.TrimSpace(proc.Binary)
		if binary != "" {
			labels["binary"] = binary
		}
		if proc.Arguments != "" {
			annotations["arguments"] = strings.TrimSpace(proc.Arguments)
		}
		if proc.PID != 0 {
			annotations["pid"] = strconv.FormatUint(uint64(proc.PID), 10)
		}
		if proc.Pod != nil {
			ns = strings.TrimSpace(proc.Pod.Namespace)
			podName = strings.TrimSpace(proc.Pod.Name)
			workload = firstNonEmpty(proc.Pod.Workload, podName)
			if ns != "" {
				labels["namespace"] = ns
			}
			if podName != "" {
				labels["pod"] = podName
			}
			if workload != "" {
				labels["workload"] = workload
			}
			if proc.Pod.WorkloadKind != "" {
				labels["workload_kind"] = strings.TrimSpace(proc.Pod.WorkloadKind)
			}
			for k, v := range proc.Pod.PodLabels {
				if _, exists := labels[k]; !exists {
					labels[k] = v
				}
			}
			if proc.Pod.Container != nil {
				if proc.Pod.Container.Name != "" {
					labels["container"] = strings.TrimSpace(proc.Pod.Container.Name)
				}
				if proc.Pod.Container.Image != nil && proc.Pod.Container.Image.Name != "" {
					annotations["image"] = strings.TrimSpace(proc.Pod.Container.Image.Name)
				}
			}
		}
	}
	if parent != nil && strings.TrimSpace(parent.Binary) != "" {
		annotations["parent_binary"] = strings.TrimSpace(parent.Binary)
	}

	if workload == "" || ns == "" {
		infWL, infNS := InferWorkloadAndNamespace(labels, annotations)
		if workload == "" {
			workload = infWL
		}
		if ns == "" {
			ns = infNS
		}
	}

	severity := classifyTetragonSeverity(eventType, action, policyName)
	title := fmt.Sprintf("Tetragon %s: %s", eventType, firstNonEmpty(policyName, binary, functionName, "runtime event"))
	if workload != "" {
		title = fmt.Sprintf("Tetragon %s on %s: %s", eventType, workload, firstNonEmpty(policyName, binary, functionName, "runtime event"))
	}
	summary := firstNonEmpty(
		message,
		fmt.Sprintf("Kernel runtime event %s (binary=%s action=%s policy=%s) in %s/%s",
			eventType, firstNonEmpty(binary, "unknown"), firstNonEmpty(action, "Post"),
			firstNonEmpty(policyName, "default"), firstNonEmpty(ns, "default"), firstNonEmpty(podName, workload, "host")),
	)

	rawCopy := raw
	if len(rawCopy) == 0 {
		if b, err := json.Marshal(ev); err == nil {
			rawCopy = b
		}
	}

	fp := ComputeFingerprint(
		SourceTetragon,
		eventType,
		ns,
		workload,
		policyName,
		binary,
		functionName,
		action,
	)

	env := AlertEnvelope{
		Source:      SourceTetragon,
		Fingerprint: fp,
		Severity:    severity,
		Status:      AlertStatusFiring,
		Title:       title,
		Summary:     summary,
		Labels:      labels,
		Annotations: annotations,
		Workload:    workload,
		Namespace:   ns,
		StartsAt:    parseFlexibleTime(ev.Time),
		Raw:         rawCopy,
	}
	if err := env.Validate(); err != nil {
		return AlertEnvelope{}, err
	}
	return env, nil
}

func classifyTetragonSeverity(eventType, action, policyName string) string {
	actUpper := strings.ToUpper(strings.TrimSpace(action))
	if strings.Contains(actUpper, "SIGKILL") || strings.Contains(actUpper, "OVERRIDE") || strings.Contains(actUpper, "DENY") {
		return SeverityCritical
	}
	polLower := strings.ToLower(strings.TrimSpace(policyName))
	if strings.Contains(polLower, "escape") || strings.Contains(polLower, "priv") || strings.Contains(polLower, "rootkit") {
		return SeverityCritical
	}
	switch eventType {
	case "process_kprobe", "process_lsm", "process_tracepoint":
		return SeverityHigh
	default:
		return SeverityWarning
	}
}

// TetragonClient streams normalized runtime security events from a Cilium Tetragon gRPC endpoint.
type TetragonClient interface {
	StreamEvents(ctx context.Context, limit int) ([]AlertEnvelope, error)
	Close() error
}

// TetragonClientConfig configures a TetragonGRPCClient.
type TetragonClientConfig struct {
	Endpoint      string // grpc://host:port or grpcs://host:port
	TLSServerName string
	BearerToken   string
	DialOptions   []grpc.DialOption
}

// TetragonGRPCClient connects to a Cilium Tetragon gRPC API without privileged host access.
type TetragonGRPCClient struct {
	conn        *grpc.ClientConn
	bearerToken string
}

// NewTetragonGRPCClient dials a Cilium Tetragon gRPC endpoint.
func NewTetragonGRPCClient(cfg TetragonClientConfig) (*TetragonGRPCClient, error) {
	target, useTLS, hostName, err := parseGRPCConnectorEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("connector: tetragon endpoint: %w", err)
	}

	opts := make([]grpc.DialOption, 0, len(cfg.DialOptions)+2)
	if useTLS {
		serverName := firstNonEmpty(cfg.TLSServerName, hostName)
		tlsCfg := &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: serverName,
		}
		opts = append(opts, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	} else {
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}
	opts = append(opts, cfg.DialOptions...)

	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, fmt.Errorf("connector: dial tetragon %q: %w", target, err)
	}
	return &TetragonGRPCClient{
		conn:        conn,
		bearerToken: strings.TrimSpace(cfg.BearerToken),
	}, nil
}

// Close releases the underlying gRPC connection.
func (c *TetragonGRPCClient) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// StreamEvents streams up to limit Tetragon runtime events and normalizes them into AlertEnvelopes.
func (c *TetragonGRPCClient) StreamEvents(ctx context.Context, limit int) ([]AlertEnvelope, error) {
	if c == nil || c.conn == nil {
		return nil, errors.New("connector: tetragon gRPC client is not initialized")
	}

	rpcCtx := ctx
	if c.bearerToken != "" {
		rpcCtx = metadata.AppendToOutgoingContext(rpcCtx, "authorization", "Bearer "+c.bearerToken)
	}

	desc := &grpc.StreamDesc{
		StreamName:    "GetEvents",
		ServerStreams: true,
	}
	stream, err := c.conn.NewStream(rpcCtx, desc, TetragonGetEventsMethod, grpc.ForceCodec(rawBytesCodec{}))
	if err != nil {
		return nil, fmt.Errorf("connector: open tetragon GetEvents stream: %w", err)
	}
	if err := stream.SendMsg(&rawProtoFrame{}); err != nil {
		return nil, fmt.Errorf("connector: send tetragon GetEvents request: %w", err)
	}
	if err := stream.CloseSend(); err != nil {
		return nil, fmt.Errorf("connector: close tetragon GetEvents send: %w", err)
	}

	var out []AlertEnvelope
	for {
		var frame rawProtoFrame
		recvErr := stream.RecvMsg(&frame)
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			return nil, fmt.Errorf("connector: receive tetragon event: %w", recvErr)
		}
		ev, ok, decErr := decodeTetragonGetEventsResponse(frame.data)
		if decErr != nil {
			return nil, fmt.Errorf("connector: decode tetragon event: %w", decErr)
		}
		if !ok {
			continue
		}
		env, normErr := NormalizeTetragonEvent(ev, nil)
		if normErr != nil {
			return nil, fmt.Errorf("connector: normalize tetragon event: %w", normErr)
		}
		out = append(out, env)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// EncodeTetragonGetEventsResponse encodes a TetragonEvent into a wire-compatible
// tetragon.GetEventsResponse protobuf frame (field 1=process_exec, 9=process_kprobe,
// 1000=node_name, 1001=time).
func EncodeTetragonGetEventsResponse(ev TetragonEvent) []byte {
	var b []byte
	if ev.ProcessExec != nil {
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendBytes(b, encodeTetragonProcessEvent(ev.ProcessExec))
	}
	if ev.ProcessKprobe != nil {
		b = protowire.AppendTag(b, 9, protowire.BytesType)
		b = protowire.AppendBytes(b, encodeTetragonPolicyEvent(ev.ProcessKprobe))
	}
	if ev.NodeName != "" {
		b = protowire.AppendTag(b, 1000, protowire.BytesType)
		b = protowire.AppendString(b, ev.NodeName)
	}
	if ts := parseFlexibleTime(ev.Time); !ts.IsZero() {
		b = protowire.AppendTag(b, 1001, protowire.BytesType)
		b = protowire.AppendBytes(b, encodeProtoTimestamp(ts))
	}
	return b
}

func encodeTetragonProcessEvent(pe *TetragonProcessEvent) []byte {
	var b []byte
	if pe.Process != nil {
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendBytes(b, encodeTetragonProcess(pe.Process))
	}
	if pe.Parent != nil {
		b = protowire.AppendTag(b, 2, protowire.BytesType)
		b = protowire.AppendBytes(b, encodeTetragonProcess(pe.Parent))
	}
	return b
}

func encodeTetragonPolicyEvent(pe *TetragonPolicyEvent) []byte {
	var b []byte
	if pe.Process != nil {
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendBytes(b, encodeTetragonProcess(pe.Process))
	}
	if pe.Parent != nil {
		b = protowire.AppendTag(b, 2, protowire.BytesType)
		b = protowire.AppendBytes(b, encodeTetragonProcess(pe.Parent))
	}
	if pe.FunctionName != "" {
		b = protowire.AppendTag(b, 3, protowire.BytesType)
		b = protowire.AppendString(b, pe.FunctionName)
	}
	if pe.PolicyName != "" {
		b = protowire.AppendTag(b, 6, protowire.BytesType)
		b = protowire.AppendString(b, pe.PolicyName)
	}
	if pe.Action != "" {
		b = protowire.AppendTag(b, 7, protowire.BytesType)
		b = protowire.AppendString(b, pe.Action)
	}
	if pe.Message != "" {
		b = protowire.AppendTag(b, 8, protowire.BytesType)
		b = protowire.AppendString(b, pe.Message)
	}
	return b
}

func encodeTetragonProcess(p *TetragonProcess) []byte {
	var b []byte
	if p.ExecID != "" {
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendString(b, p.ExecID)
	}
	if p.PID != 0 {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(p.PID))
	}
	if p.Binary != "" {
		b = protowire.AppendTag(b, 5, protowire.BytesType)
		b = protowire.AppendString(b, p.Binary)
	}
	if p.Arguments != "" {
		b = protowire.AppendTag(b, 6, protowire.BytesType)
		b = protowire.AppendString(b, p.Arguments)
	}
	if p.Pod != nil {
		var pod []byte
		if p.Pod.Namespace != "" {
			pod = protowire.AppendTag(pod, 1, protowire.BytesType)
			pod = protowire.AppendString(pod, p.Pod.Namespace)
		}
		if p.Pod.Name != "" {
			pod = protowire.AppendTag(pod, 2, protowire.BytesType)
			pod = protowire.AppendString(pod, p.Pod.Name)
		}
		if p.Pod.Workload != "" {
			pod = protowire.AppendTag(pod, 3, protowire.BytesType)
			pod = protowire.AppendString(pod, p.Pod.Workload)
		}
		b = protowire.AppendTag(b, 10, protowire.BytesType)
		b = protowire.AppendBytes(b, pod)
	}
	return b
}

func decodeTetragonGetEventsResponse(data []byte) (TetragonEvent, bool, error) {
	var ev TetragonEvent
	hasEvent := false
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return TetragonEvent{}, false, protowire.ParseError(n)
		}
		data = data[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return TetragonEvent{}, false, protowire.ParseError(m)
			}
			data = data[m:]
			ev.ProcessExec = decodeTetragonProcessEvent(v)
			hasEvent = true
		case num == 9 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return TetragonEvent{}, false, protowire.ParseError(m)
			}
			data = data[m:]
			ev.ProcessKprobe = decodeTetragonPolicyEvent(v)
			hasEvent = true
		case num == 1000 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return TetragonEvent{}, false, protowire.ParseError(m)
			}
			data = data[m:]
			ev.NodeName = v
		case num == 1001 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return TetragonEvent{}, false, protowire.ParseError(m)
			}
			data = data[m:]
			if ts := decodeProtoTimestamp(v); !ts.IsZero() {
				ev.Time = ts.Format(time.RFC3339Nano)
			}
		default:
			m := protowire.ConsumeFieldValue(num, typ, data)
			if m < 0 {
				return TetragonEvent{}, false, protowire.ParseError(m)
			}
			data = data[m:]
		}
	}
	return ev, hasEvent, nil
}

func decodeTetragonProcessEvent(data []byte) *TetragonProcessEvent {
	pe := &TetragonProcessEvent{}
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return pe
		}
		data = data[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return pe
			}
			data = data[m:]
			pe.Process = decodeTetragonProcess(v)
		case num == 2 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return pe
			}
			data = data[m:]
			pe.Parent = decodeTetragonProcess(v)
		default:
			m := protowire.ConsumeFieldValue(num, typ, data)
			if m < 0 {
				return pe
			}
			data = data[m:]
		}
	}
	return pe
}

func decodeTetragonPolicyEvent(data []byte) *TetragonPolicyEvent {
	pe := &TetragonPolicyEvent{}
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return pe
		}
		data = data[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return pe
			}
			data = data[m:]
			pe.Process = decodeTetragonProcess(v)
		case num == 2 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return pe
			}
			data = data[m:]
			pe.Parent = decodeTetragonProcess(v)
		case num == 3 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return pe
			}
			data = data[m:]
			pe.FunctionName = v
		case num == 6 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return pe
			}
			data = data[m:]
			pe.PolicyName = v
		case num == 7 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return pe
			}
			data = data[m:]
			pe.Action = v
		case num == 8 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return pe
			}
			data = data[m:]
			pe.Message = v
		default:
			m := protowire.ConsumeFieldValue(num, typ, data)
			if m < 0 {
				return pe
			}
			data = data[m:]
		}
	}
	return pe
}

func decodeTetragonProcess(data []byte) *TetragonProcess {
	p := &TetragonProcess{}
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return p
		}
		data = data[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return p
			}
			data = data[m:]
			p.ExecID = v
		case num == 2 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(data)
			if m < 0 {
				return p
			}
			data = data[m:]
			p.PID = clampUint32(v)
		case num == 5 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return p
			}
			data = data[m:]
			p.Binary = v
		case num == 6 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return p
			}
			data = data[m:]
			p.Arguments = v
		case num == 10 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return p
			}
			data = data[m:]
			p.Pod = decodeTetragonPod(v)
		default:
			m := protowire.ConsumeFieldValue(num, typ, data)
			if m < 0 {
				return p
			}
			data = data[m:]
		}
	}
	return p
}

func decodeTetragonPod(data []byte) *TetragonPod {
	pod := &TetragonPod{}
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return pod
		}
		data = data[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return pod
			}
			data = data[m:]
			pod.Namespace = v
		case num == 2 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return pod
			}
			data = data[m:]
			pod.Name = v
		case num == 3 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return pod
			}
			data = data[m:]
			pod.Workload = v
		default:
			m := protowire.ConsumeFieldValue(num, typ, data)
			if m < 0 {
				return pod
			}
			data = data[m:]
		}
	}
	return pod
}
