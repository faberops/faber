package connector

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"
)

// HubbleRelayGetFlowsMethod is the standard Cilium Hubble Relay streaming RPC path.
const HubbleRelayGetFlowsMethod = "/observer.Observer/GetFlows"

// FlowVerdict classifies a Cilium Hubble network flow verdict.
type FlowVerdict string

const (
	// FlowVerdictUnknown represents an unset Hubble flow verdict.
	FlowVerdictUnknown FlowVerdict = "UNKNOWN"
	// FlowVerdictForwarded indicates the packet or request was forwarded.
	FlowVerdictForwarded FlowVerdict = "FORWARDED"
	// FlowVerdictDropped indicates the packet or flow was dropped by Cilium policy or datapath.
	FlowVerdictDropped FlowVerdict = "DROPPED"
	// FlowVerdictError indicates a datapath or L7 error verdict.
	FlowVerdictError FlowVerdict = "ERROR"
	// FlowVerdictAudit indicates a policy audit verdict.
	FlowVerdictAudit FlowVerdict = "AUDIT"
	// FlowVerdictRedirected indicates a proxy redirect verdict.
	FlowVerdictRedirected FlowVerdict = "REDIRECTED"
)

// HubbleAnomalyKind classifies actionable kernel and L7 network anomalies from Hubble Relay.
type HubbleAnomalyKind string

const (
	// HubbleAnomalyNone indicates a healthy flow with no anomaly.
	HubbleAnomalyNone HubbleAnomalyKind = ""
	// HubbleAnomalyDropped indicates a kernel or network-policy DROPPED flow.
	HubbleAnomalyDropped HubbleAnomalyKind = "dropped"
	// HubbleAnomalyDNSError indicates a non-zero DNS response code (for example NXDOMAIN or SERVFAIL).
	HubbleAnomalyDNSError HubbleAnomalyKind = "dns_error"
	// HubbleAnomalyTCPRST indicates a TCP connection reset (RST flag).
	HubbleAnomalyTCPRST HubbleAnomalyKind = "tcp_rst"
	// HubbleAnomalyL75xx indicates an L7 HTTP 5xx server error response.
	HubbleAnomalyL75xx HubbleAnomalyKind = "l7_5xx"
)

// FlowEndpoint describes the source or destination Kubernetes endpoint of a Hubble flow.
type FlowEndpoint struct {
	Namespace string   `json:"namespace,omitempty"`
	PodName   string   `json:"podName,omitempty"`
	Workload  string   `json:"workload,omitempty"`
	Labels    []string `json:"labels,omitempty"`
}

// FlowTCPFlags captures TCP header flags observed on a flow.
type FlowTCPFlags struct {
	FIN bool `json:"fin,omitempty"`
	SYN bool `json:"syn,omitempty"`
	RST bool `json:"rst,omitempty"`
	PSH bool `json:"psh,omitempty"`
	ACK bool `json:"ack,omitempty"`
}

// FlowL4 captures Layer 4 transport metadata on a Hubble flow.
type FlowL4 struct {
	Protocol        string        `json:"protocol,omitempty"`
	SourcePort      uint32        `json:"sourcePort,omitempty"`
	DestinationPort uint32        `json:"destinationPort,omitempty"`
	TCPFlags        *FlowTCPFlags `json:"tcpFlags,omitempty"`
}

// FlowDNS captures Layer 7 DNS inspection details from Hubble.
type FlowDNS struct {
	Query  string   `json:"query,omitempty"`
	RCode  uint32   `json:"rcode,omitempty"`
	QTypes []string `json:"qtypes,omitempty"`
}

// FlowHTTP captures Layer 7 HTTP inspection details from Hubble.
type FlowHTTP struct {
	Code     uint32 `json:"code,omitempty"`
	Method   string `json:"method,omitempty"`
	URL      string `json:"url,omitempty"`
	Protocol string `json:"protocol,omitempty"`
}

// FlowL7 captures Layer 7 protocol visibility metadata from Hubble.
type FlowL7 struct {
	Type string    `json:"type,omitempty"`
	DNS  *FlowDNS  `json:"dns,omitempty"`
	HTTP *FlowHTTP `json:"http,omitempty"`
}

// FlowEvent models a normalized Cilium Hubble Relay flow record.
type FlowEvent struct {
	Time          time.Time    `json:"time,omitempty"`
	Verdict       FlowVerdict  `json:"verdict"`
	DropReason    uint32       `json:"dropReason,omitempty"`
	DropReasonStr string       `json:"dropReasonStr,omitempty"`
	SourceIP      string       `json:"sourceIp,omitempty"`
	DestinationIP string       `json:"destinationIp,omitempty"`
	Source        FlowEndpoint `json:"source"`
	Destination   FlowEndpoint `json:"destination"`
	L4            *FlowL4      `json:"l4,omitempty"`
	L7            *FlowL7      `json:"l7,omitempty"`
	NodeName      string       `json:"nodeName,omitempty"`
	Summary       string       `json:"summary,omitempty"`
}

// IsDropped reports whether the flow was dropped at the kernel or policy layer.
func (f FlowEvent) IsDropped() bool {
	return f.Verdict == FlowVerdictDropped || f.Verdict == FlowVerdictError
}

// IsDNSError reports whether the flow observed a non-zero DNS response code.
func (f FlowEvent) IsDNSError() bool {
	return f.L7 != nil && f.L7.DNS != nil && f.L7.DNS.RCode != 0
}

// IsTCPRST reports whether the flow carried a TCP RST flag.
func (f FlowEvent) IsTCPRST() bool {
	return f.L4 != nil && f.L4.TCPFlags != nil && f.L4.TCPFlags.RST
}

// IsL75xx reports whether the flow observed an HTTP 5xx response.
func (f FlowEvent) IsL75xx() bool {
	return f.L7 != nil && f.L7.HTTP != nil && f.L7.HTTP.Code >= 500 && f.L7.HTTP.Code < 600
}

// AnomalyKind classifies f into a primary actionable network anomaly or HubbleAnomalyNone.
func (f FlowEvent) AnomalyKind() HubbleAnomalyKind {
	switch {
	case f.IsDropped():
		return HubbleAnomalyDropped
	case f.IsDNSError():
		return HubbleAnomalyDNSError
	case f.IsL75xx():
		return HubbleAnomalyL75xx
	case f.IsTCPRST():
		return HubbleAnomalyTCPRST
	default:
		return HubbleAnomalyNone
	}
}

// FlowToEnvelope converts an anomalous Hubble FlowEvent into a normalized AlertEnvelope.
// Healthy flows return (AlertEnvelope{}, false).
func FlowToEnvelope(f FlowEvent) (AlertEnvelope, bool) {
	kind := f.AnomalyKind()
	if kind == HubbleAnomalyNone {
		return AlertEnvelope{}, false
	}

	ns := firstNonEmpty(f.Destination.Namespace, f.Source.Namespace)
	workload := firstNonEmpty(
		f.Destination.Workload,
		f.Destination.PodName,
		f.Source.Workload,
		f.Source.PodName,
	)

	labels := map[string]string{
		"anomaly":     string(kind),
		"verdict":     string(f.Verdict),
		"node":        strings.TrimSpace(f.NodeName),
		"source_ns":   strings.TrimSpace(f.Source.Namespace),
		"dest_ns":     strings.TrimSpace(f.Destination.Namespace),
		"source_pod":  strings.TrimSpace(f.Source.PodName),
		"dest_pod":    strings.TrimSpace(f.Destination.PodName),
		"source_ip":   strings.TrimSpace(f.SourceIP),
		"dest_ip":     strings.TrimSpace(f.DestinationIP),
		"destination": firstNonEmpty(f.Destination.Workload, f.Destination.PodName, f.DestinationIP),
	}
	for k, v := range labels {
		if v == "" {
			delete(labels, k)
		}
	}
	if ns != "" {
		labels["namespace"] = ns
	}
	if workload != "" {
		labels["workload"] = workload
	}

	annotations := map[string]string{}
	severity := SeverityWarning
	var title, summary string

	switch kind {
	case HubbleAnomalyDropped:
		severity = SeverityHigh
		reason := firstNonEmpty(f.DropReasonStr, fmt.Sprintf("code=%d", f.DropReason))
		labels["drop_reason"] = reason
		title = fmt.Sprintf("Hubble DROPPED flow to %s (%s)", firstNonEmpty(workload, f.DestinationIP, "unknown"), reason)
		summary = firstNonEmpty(f.Summary, fmt.Sprintf("Kernel/Cilium dropped flow from %s/%s to %s/%s (%s)",
			f.Source.Namespace, f.Source.PodName, f.Destination.Namespace, f.Destination.PodName, reason))
	case HubbleAnomalyDNSError:
		severity = SeverityHigh
		rcode := dnsRCodeName(f.L7.DNS.RCode)
		labels["dns_rcode"] = rcode
		annotations["dns_query"] = f.L7.DNS.Query
		title = fmt.Sprintf("Hubble DNS error %s for %s", rcode, firstNonEmpty(f.L7.DNS.Query, workload))
		summary = firstNonEmpty(f.Summary, fmt.Sprintf("DNS query %q from %s/%s returned %s",
			f.L7.DNS.Query, f.Source.Namespace, f.Source.PodName, rcode))
	case HubbleAnomalyL75xx:
		severity = SeverityHigh
		codeStr := strconv.FormatUint(uint64(f.L7.HTTP.Code), 10)
		labels["http_status"] = codeStr
		annotations["http_method"] = f.L7.HTTP.Method
		annotations["http_url"] = f.L7.HTTP.URL
		title = fmt.Sprintf("Hubble L7 HTTP %s on %s", codeStr, firstNonEmpty(workload, f.L7.HTTP.URL))
		summary = firstNonEmpty(f.Summary, fmt.Sprintf("HTTP %s %s returned %s for %s/%s",
			f.L7.HTTP.Method, f.L7.HTTP.URL, codeStr, f.Destination.Namespace, f.Destination.PodName))
	case HubbleAnomalyTCPRST:
		severity = SeverityWarning
		title = fmt.Sprintf("Hubble TCP RST on %s", firstNonEmpty(workload, f.DestinationIP))
		summary = firstNonEmpty(f.Summary, fmt.Sprintf("TCP reset observed between %s/%s and %s/%s",
			f.Source.Namespace, f.Source.PodName, f.Destination.Namespace, f.Destination.PodName))
	}

	var raw json.RawMessage
	if b, err := json.Marshal(f); err == nil {
		raw = b
	}
	fp := ComputeFingerprint(
		SourceHubble,
		string(kind),
		ns,
		workload,
		labels["drop_reason"],
		labels["dns_rcode"],
		labels["http_status"],
		annotations["dns_query"],
	)

	return AlertEnvelope{
		Source:      SourceHubble,
		Fingerprint: fp,
		Severity:    severity,
		Status:      AlertStatusFiring,
		Title:       title,
		Summary:     summary,
		Labels:      labels,
		Annotations: annotations,
		Workload:    workload,
		Namespace:   ns,
		StartsAt:    f.Time.UTC(),
		Raw:         raw,
	}, true
}

// FlowFilter narrows Hubble Relay flow queries and post-action health checks.
type FlowFilter struct {
	Namespaces   []string
	Workloads    []string
	Verdicts     []FlowVerdict
	Since        time.Time
	Until        time.Time
	Limit        uint64
	MaxDropped   int
	MaxDNSErrors int
	MaxTCPRSTs   int
	MaxL75xx     int
}

// FlowHealthReport summarizes network flow health observed through Hubble Relay
// for deterministic postCheck and post-merge verification.
type FlowHealthReport struct {
	Healthy         bool            `json:"healthy"`
	TotalFlows      int             `json:"totalFlows"`
	DroppedCount    int             `json:"droppedCount"`
	DNSErrorCount   int             `json:"dnsErrorCount"`
	TCPRSTCount     int             `json:"tcpRstCount"`
	L75xxCount      int             `json:"l75xxCount"`
	Summary         string          `json:"summary"`
	SampleAnomalies []AlertEnvelope `json:"sampleAnomalies,omitempty"`
}

// HubbleClient defines the read-only client contract for Cilium Hubble Relay.
// Faber connects to the cluster's existing Hubble Relay over gRPC without
// deploying any privileged Faber eBPF DaemonSet.
type HubbleClient interface {
	QueryFlows(ctx context.Context, filter FlowFilter) ([]FlowEvent, error)
	VerifyFlowHealth(ctx context.Context, filter FlowFilter) (FlowHealthReport, error)
	Close() error
}

// HubbleClientConfig configures a HubbleGRPCClient.
type HubbleClientConfig struct {
	Endpoint      string // grpc://host:port or grpcs://host:port
	TLSServerName string
	BearerToken   string
	DialOptions   []grpc.DialOption
}

// HubbleGRPCClient connects to a Cilium Hubble Relay gRPC endpoint using
// standard protobuf wire framing with zero privileged host access.
type HubbleGRPCClient struct {
	conn        *grpc.ClientConn
	bearerToken string
}

// NewHubbleGRPCClient dials a Cilium Hubble Relay gRPC endpoint.
func NewHubbleGRPCClient(cfg HubbleClientConfig) (*HubbleGRPCClient, error) {
	target, useTLS, hostName, err := parseGRPCConnectorEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("connector: hubble endpoint: %w", err)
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
		return nil, fmt.Errorf("connector: dial hubble relay %q: %w", target, err)
	}
	return &HubbleGRPCClient{
		conn:        conn,
		bearerToken: strings.TrimSpace(cfg.BearerToken),
	}, nil
}

// Close releases the underlying gRPC connection.
func (c *HubbleGRPCClient) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// QueryFlows streams flows matching filter from Cilium Hubble Relay's
// /observer.Observer/GetFlows RPC.
func (c *HubbleGRPCClient) QueryFlows(ctx context.Context, filter FlowFilter) ([]FlowEvent, error) {
	if c == nil || c.conn == nil {
		return nil, errors.New("connector: hubble gRPC client is not initialized")
	}

	rpcCtx := ctx
	if c.bearerToken != "" {
		rpcCtx = metadata.AppendToOutgoingContext(rpcCtx, "authorization", "Bearer "+c.bearerToken)
	}

	desc := &grpc.StreamDesc{
		StreamName:    "GetFlows",
		ServerStreams: true,
	}
	stream, err := c.conn.NewStream(rpcCtx, desc, HubbleRelayGetFlowsMethod, grpc.ForceCodec(rawBytesCodec{}))
	if err != nil {
		return nil, fmt.Errorf("connector: open hubble GetFlows stream: %w", err)
	}

	reqBytes := encodeHubbleGetFlowsRequest(filter)
	if err := stream.SendMsg(&rawProtoFrame{data: reqBytes}); err != nil {
		return nil, fmt.Errorf("connector: send hubble GetFlows request: %w", err)
	}
	if err := stream.CloseSend(); err != nil {
		return nil, fmt.Errorf("connector: close hubble GetFlows send: %w", err)
	}

	var flows []FlowEvent
	limit := filter.Limit
	for {
		var frame rawProtoFrame
		recvErr := stream.RecvMsg(&frame)
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			return nil, fmt.Errorf("connector: receive hubble flow: %w", recvErr)
		}
		flow, ok, decErr := decodeHubbleGetFlowsResponse(frame.data)
		if decErr != nil {
			return nil, fmt.Errorf("connector: decode hubble flow: %w", decErr)
		}
		if !ok {
			continue
		}
		if !matchesFlowFilter(flow, filter) {
			continue
		}
		flows = append(flows, flow)
		if limit > 0 && uint64(len(flows)) >= limit {
			break
		}
	}
	return flows, nil
}

// VerifyFlowHealth queries Hubble Relay for flows matching filter and evaluates
// kernel DROPPED, DNS error, TCP RST, and L7 5xx thresholds.
func (c *HubbleGRPCClient) VerifyFlowHealth(ctx context.Context, filter FlowFilter) (FlowHealthReport, error) {
	flows, err := c.QueryFlows(ctx, filter)
	if err != nil {
		return FlowHealthReport{}, err
	}
	return EvaluateFlowHealth(flows, filter), nil
}

// EvaluateFlowHealth computes a deterministic FlowHealthReport from a slice of
// Hubble flows and threshold limits in filter.
func EvaluateFlowHealth(flows []FlowEvent, filter FlowFilter) FlowHealthReport {
	report := FlowHealthReport{
		Healthy:    true,
		TotalFlows: len(flows),
	}

	const maxSamples = 5
	for _, flow := range flows {
		if !matchesFlowFilter(flow, filter) {
			continue
		}
		if flow.IsDropped() {
			report.DroppedCount++
		}
		if flow.IsDNSError() {
			report.DNSErrorCount++
		}
		if flow.IsTCPRST() {
			report.TCPRSTCount++
		}
		if flow.IsL75xx() {
			report.L75xxCount++
		}
		if len(report.SampleAnomalies) < maxSamples {
			if env, anomalous := FlowToEnvelope(flow); anomalous {
				report.SampleAnomalies = append(report.SampleAnomalies, env)
			}
		}
	}

	var failures []string
	if report.DroppedCount > filter.MaxDropped {
		failures = append(failures, fmt.Sprintf("dropped=%d (max %d)", report.DroppedCount, filter.MaxDropped))
	}
	if report.DNSErrorCount > filter.MaxDNSErrors {
		failures = append(failures, fmt.Sprintf("dns_errors=%d (max %d)", report.DNSErrorCount, filter.MaxDNSErrors))
	}
	if report.TCPRSTCount > filter.MaxTCPRSTs {
		failures = append(failures, fmt.Sprintf("tcp_rst=%d (max %d)", report.TCPRSTCount, filter.MaxTCPRSTs))
	}
	if report.L75xxCount > filter.MaxL75xx {
		failures = append(failures, fmt.Sprintf("l7_5xx=%d (max %d)", report.L75xxCount, filter.MaxL75xx))
	}

	if len(failures) > 0 {
		report.Healthy = false
		report.Summary = fmt.Sprintf("hubble flow health failed across %d flows: %s", report.TotalFlows, strings.Join(failures, ", "))
	} else {
		report.Summary = fmt.Sprintf("hubble flow health passed across %d flows (0 anomalies above threshold)", report.TotalFlows)
	}
	return report
}

func matchesFlowFilter(f FlowEvent, filter FlowFilter) bool {
	if !filter.Since.IsZero() && !f.Time.IsZero() && f.Time.Before(filter.Since) {
		return false
	}
	if !filter.Until.IsZero() && !f.Time.IsZero() && f.Time.After(filter.Until) {
		return false
	}
	if len(filter.Verdicts) > 0 && !slices.Contains(filter.Verdicts, f.Verdict) {
		return false
	}
	if len(filter.Namespaces) > 0 {
		if !slices.Contains(filter.Namespaces, f.Source.Namespace) &&
			!slices.Contains(filter.Namespaces, f.Destination.Namespace) {
			return false
		}
	}
	if len(filter.Workloads) > 0 {
		matched := false
		for _, w := range filter.Workloads {
			if matchesEndpointWorkload(f.Source, w) || matchesEndpointWorkload(f.Destination, w) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func matchesEndpointWorkload(ep FlowEndpoint, workload string) bool {
	w := strings.TrimSpace(workload)
	if w == "" {
		return false
	}
	if strings.EqualFold(ep.Workload, w) || strings.EqualFold(ep.PodName, w) {
		return true
	}
	if strings.HasPrefix(strings.ToLower(ep.PodName), strings.ToLower(w)+"-") {
		return true
	}
	return false
}

func dnsRCodeName(rcode uint32) string {
	switch rcode {
	case 0:
		return "NOERROR"
	case 1:
		return "FORMERR"
	case 2:
		return "SERVFAIL"
	case 3:
		return "NXDOMAIN"
	case 4:
		return "NOTIMP"
	case 5:
		return "REFUSED"
	default:
		return fmt.Sprintf("RCODE_%d", rcode)
	}
}

func parseGRPCConnectorEndpoint(raw string) (target string, useTLS bool, hostName string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, "", errors.New("endpoint URL is required")
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "grpc://" + trimmed
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", false, "", fmt.Errorf("invalid URL %q: %w", raw, err)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "grpc", "http":
		useTLS = false
	case "grpcs", "https":
		useTLS = true
	default:
		return "", false, "", fmt.Errorf("unsupported gRPC scheme %q", parsed.Scheme)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return "", false, "", fmt.Errorf("missing host in endpoint %q", raw)
	}
	return parsed.Host, useTLS, parsed.Hostname(), nil
}

// rawProtoFrame carries pre-encoded protobuf wire bytes over grpc.ForceCodec.
type rawProtoFrame struct {
	data []byte
}

type rawBytesCodec struct{}

func (rawBytesCodec) Marshal(v any) ([]byte, error) {
	frame, ok := v.(*rawProtoFrame)
	if !ok {
		return nil, fmt.Errorf("connector: unexpected rawProtoFrame type %T", v)
	}
	return frame.data, nil
}

func (rawBytesCodec) Unmarshal(data []byte, v any) error {
	frame, ok := v.(*rawProtoFrame)
	if !ok {
		return fmt.Errorf("connector: unexpected rawProtoFrame target %T", v)
	}
	frame.data = append(frame.data[:0], data...)
	return nil
}

func (rawBytesCodec) Name() string {
	return "proto"
}

var _ encoding.Codec = rawBytesCodec{}

// encodeHubbleGetFlowsRequest encodes a Cilium observer.GetFlowsRequest protobuf message.
func encodeHubbleGetFlowsRequest(filter FlowFilter) []byte {
	var b []byte
	if filter.Limit > 0 {
		b = protowire.AppendTag(b, 1, protowire.VarintType)
		b = protowire.AppendVarint(b, filter.Limit)
	}
	if len(filter.Namespaces) > 0 || len(filter.Workloads) > 0 || len(filter.Verdicts) > 0 {
		wf := encodeHubbleFlowFilter(filter)
		if len(wf) > 0 {
			b = protowire.AppendTag(b, 5, protowire.BytesType)
			b = protowire.AppendBytes(b, wf)
		}
	}
	if !filter.Since.IsZero() {
		ts := encodeProtoTimestamp(filter.Since)
		b = protowire.AppendTag(b, 7, protowire.BytesType)
		b = protowire.AppendBytes(b, ts)
	}
	if !filter.Until.IsZero() {
		ts := encodeProtoTimestamp(filter.Until)
		b = protowire.AppendTag(b, 8, protowire.BytesType)
		b = protowire.AppendBytes(b, ts)
	}
	return b
}

func encodeHubbleFlowFilter(filter FlowFilter) []byte {
	var b []byte
	for _, ns := range filter.Namespaces {
		if trimmed := strings.TrimSpace(ns); trimmed != "" {
			b = protowire.AppendTag(b, 7, protowire.BytesType)
			b = protowire.AppendString(b, trimmed+"/")
		}
	}
	for _, v := range filter.Verdicts {
		if code := verdictToProto(v); code != 0 {
			b = protowire.AppendTag(b, 5, protowire.VarintType)
			b = protowire.AppendVarint(b, code)
		}
	}
	return b
}

// EncodeHubbleGetFlowsResponse encodes a FlowEvent as a wire-compatible Cilium
// observer.GetFlowsResponse protobuf frame (used by unit tests and in-process mock relays).
func EncodeHubbleGetFlowsResponse(flow FlowEvent) []byte {
	flowBytes := encodeHubbleFlow(flow)
	var b []byte
	b = protowire.AppendTag(b, 1, protowire.BytesType)
	b = protowire.AppendBytes(b, flowBytes)
	if !flow.Time.IsZero() {
		b = protowire.AppendTag(b, 1000, protowire.BytesType)
		b = protowire.AppendBytes(b, encodeProtoTimestamp(flow.Time))
	}
	if flow.NodeName != "" {
		b = protowire.AppendTag(b, 1001, protowire.BytesType)
		b = protowire.AppendString(b, flow.NodeName)
	}
	return b
}

func encodeHubbleFlow(f FlowEvent) []byte {
	var b []byte
	if !f.Time.IsZero() {
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendBytes(b, encodeProtoTimestamp(f.Time))
	}
	if v := verdictToProto(f.Verdict); v != 0 {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, v)
	}
	if f.DropReason != 0 {
		b = protowire.AppendTag(b, 3, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(f.DropReason))
	}
	if f.SourceIP != "" || f.DestinationIP != "" {
		var ip []byte
		if f.SourceIP != "" {
			ip = protowire.AppendTag(ip, 1, protowire.BytesType)
			ip = protowire.AppendString(ip, f.SourceIP)
		}
		if f.DestinationIP != "" {
			ip = protowire.AppendTag(ip, 2, protowire.BytesType)
			ip = protowire.AppendString(ip, f.DestinationIP)
		}
		b = protowire.AppendTag(b, 5, protowire.BytesType)
		b = protowire.AppendBytes(b, ip)
	}
	if f.L4 != nil {
		if l4 := encodeHubbleL4(f.L4); len(l4) > 0 {
			b = protowire.AppendTag(b, 6, protowire.BytesType)
			b = protowire.AppendBytes(b, l4)
		}
	}
	if src := encodeHubbleEndpoint(f.Source); len(src) > 0 {
		b = protowire.AppendTag(b, 7, protowire.BytesType)
		b = protowire.AppendBytes(b, src)
	}
	if dst := encodeHubbleEndpoint(f.Destination); len(dst) > 0 {
		b = protowire.AppendTag(b, 8, protowire.BytesType)
		b = protowire.AppendBytes(b, dst)
	}
	if f.NodeName != "" {
		b = protowire.AppendTag(b, 11, protowire.BytesType)
		b = protowire.AppendString(b, f.NodeName)
	}
	if f.L7 != nil {
		if l7 := encodeHubbleL7(f.L7); len(l7) > 0 {
			b = protowire.AppendTag(b, 15, protowire.BytesType)
			b = protowire.AppendBytes(b, l7)
		}
	}
	if f.Summary != "" {
		b = protowire.AppendTag(b, 19, protowire.BytesType)
		b = protowire.AppendString(b, f.Summary)
	}
	return b
}

func encodeHubbleEndpoint(ep FlowEndpoint) []byte {
	var b []byte
	if ep.Namespace != "" {
		b = protowire.AppendTag(b, 3, protowire.BytesType)
		b = protowire.AppendString(b, ep.Namespace)
	}
	for _, lbl := range ep.Labels {
		b = protowire.AppendTag(b, 4, protowire.BytesType)
		b = protowire.AppendString(b, lbl)
	}
	if ep.PodName != "" {
		b = protowire.AppendTag(b, 5, protowire.BytesType)
		b = protowire.AppendString(b, ep.PodName)
	}
	if ep.Workload != "" {
		var wl []byte
		wl = protowire.AppendTag(wl, 1, protowire.BytesType)
		wl = protowire.AppendString(wl, ep.Workload)
		b = protowire.AppendTag(b, 7, protowire.BytesType)
		b = protowire.AppendBytes(b, wl)
	}
	return b
}

func encodeHubbleL4(l4 *FlowL4) []byte {
	var b []byte
	if l4.TCPFlags != nil || strings.EqualFold(l4.Protocol, "TCP") {
		var tcp []byte
		if l4.SourcePort != 0 {
			tcp = protowire.AppendTag(tcp, 1, protowire.VarintType)
			tcp = protowire.AppendVarint(tcp, uint64(l4.SourcePort))
		}
		if l4.DestinationPort != 0 {
			tcp = protowire.AppendTag(tcp, 2, protowire.VarintType)
			tcp = protowire.AppendVarint(tcp, uint64(l4.DestinationPort))
		}
		if l4.TCPFlags != nil {
			var fl []byte
			if l4.TCPFlags.FIN {
				fl = protowire.AppendTag(fl, 1, protowire.VarintType)
				fl = protowire.AppendVarint(fl, 1)
			}
			if l4.TCPFlags.SYN {
				fl = protowire.AppendTag(fl, 2, protowire.VarintType)
				fl = protowire.AppendVarint(fl, 1)
			}
			if l4.TCPFlags.RST {
				fl = protowire.AppendTag(fl, 3, protowire.VarintType)
				fl = protowire.AppendVarint(fl, 1)
			}
			if l4.TCPFlags.PSH {
				fl = protowire.AppendTag(fl, 4, protowire.VarintType)
				fl = protowire.AppendVarint(fl, 1)
			}
			if l4.TCPFlags.ACK {
				fl = protowire.AppendTag(fl, 5, protowire.VarintType)
				fl = protowire.AppendVarint(fl, 1)
			}
			if len(fl) > 0 {
				tcp = protowire.AppendTag(tcp, 3, protowire.BytesType)
				tcp = protowire.AppendBytes(tcp, fl)
			}
		}
		b = protowire.AppendTag(b, 1, protowire.BytesType)
		b = protowire.AppendBytes(b, tcp)
	}
	return b
}

func encodeHubbleL7(l7 *FlowL7) []byte {
	var b []byte
	if l7.DNS != nil {
		var dns []byte
		if l7.DNS.Query != "" {
			dns = protowire.AppendTag(dns, 1, protowire.BytesType)
			dns = protowire.AppendString(dns, l7.DNS.Query)
		}
		if l7.DNS.RCode != 0 {
			dns = protowire.AppendTag(dns, 4, protowire.VarintType)
			dns = protowire.AppendVarint(dns, uint64(l7.DNS.RCode))
		}
		for _, qt := range l7.DNS.QTypes {
			dns = protowire.AppendTag(dns, 5, protowire.BytesType)
			dns = protowire.AppendString(dns, qt)
		}
		b = protowire.AppendTag(b, 100, protowire.BytesType)
		b = protowire.AppendBytes(b, dns)
	}
	if l7.HTTP != nil {
		var hp []byte
		if l7.HTTP.Code != 0 {
			hp = protowire.AppendTag(hp, 1, protowire.VarintType)
			hp = protowire.AppendVarint(hp, uint64(l7.HTTP.Code))
		}
		if l7.HTTP.Method != "" {
			hp = protowire.AppendTag(hp, 2, protowire.BytesType)
			hp = protowire.AppendString(hp, l7.HTTP.Method)
		}
		if l7.HTTP.URL != "" {
			hp = protowire.AppendTag(hp, 3, protowire.BytesType)
			hp = protowire.AppendString(hp, l7.HTTP.URL)
		}
		if l7.HTTP.Protocol != "" {
			hp = protowire.AppendTag(hp, 4, protowire.BytesType)
			hp = protowire.AppendString(hp, l7.HTTP.Protocol)
		}
		b = protowire.AppendTag(b, 101, protowire.BytesType)
		b = protowire.AppendBytes(b, hp)
	}
	return b
}

func decodeHubbleGetFlowsResponse(data []byte) (FlowEvent, bool, error) {
	var (
		flow     FlowEvent
		hasFlow  bool
		respTime time.Time
		respNode string
	)
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return FlowEvent{}, false, protowire.ParseError(n)
		}
		data = data[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return FlowEvent{}, false, protowire.ParseError(m)
			}
			data = data[m:]
			decoded, err := decodeHubbleFlow(v)
			if err != nil {
				return FlowEvent{}, false, err
			}
			flow = decoded
			hasFlow = true
		case num == 1000 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return FlowEvent{}, false, protowire.ParseError(m)
			}
			data = data[m:]
			respTime = decodeProtoTimestamp(v)
		case num == 1001 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return FlowEvent{}, false, protowire.ParseError(m)
			}
			data = data[m:]
			respNode = v
		default:
			m := protowire.ConsumeFieldValue(num, typ, data)
			if m < 0 {
				return FlowEvent{}, false, protowire.ParseError(m)
			}
			data = data[m:]
		}
	}
	if !hasFlow {
		return FlowEvent{}, false, nil
	}
	if flow.Time.IsZero() && !respTime.IsZero() {
		flow.Time = respTime
	}
	if flow.NodeName == "" && respNode != "" {
		flow.NodeName = respNode
	}
	return flow, true, nil
}

func decodeHubbleFlow(data []byte) (FlowEvent, error) {
	var f FlowEvent
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return FlowEvent{}, protowire.ParseError(n)
		}
		data = data[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return FlowEvent{}, protowire.ParseError(m)
			}
			data = data[m:]
			f.Time = decodeProtoTimestamp(v)
		case num == 2 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(data)
			if m < 0 {
				return FlowEvent{}, protowire.ParseError(m)
			}
			data = data[m:]
			f.Verdict = verdictFromProto(v)
		case num == 3 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(data)
			if m < 0 {
				return FlowEvent{}, protowire.ParseError(m)
			}
			data = data[m:]
			f.DropReason = clampUint32(v)
		case num == 5 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return FlowEvent{}, protowire.ParseError(m)
			}
			data = data[m:]
			f.SourceIP, f.DestinationIP = decodeHubbleIP(v)
		case num == 6 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return FlowEvent{}, protowire.ParseError(m)
			}
			data = data[m:]
			f.L4 = decodeHubbleL4(v)
		case num == 7 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return FlowEvent{}, protowire.ParseError(m)
			}
			data = data[m:]
			f.Source = decodeHubbleEndpoint(v)
		case num == 8 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return FlowEvent{}, protowire.ParseError(m)
			}
			data = data[m:]
			f.Destination = decodeHubbleEndpoint(v)
		case num == 11 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return FlowEvent{}, protowire.ParseError(m)
			}
			data = data[m:]
			f.NodeName = v
		case num == 15 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return FlowEvent{}, protowire.ParseError(m)
			}
			data = data[m:]
			f.L7 = decodeHubbleL7(v)
		case num == 19 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return FlowEvent{}, protowire.ParseError(m)
			}
			data = data[m:]
			f.Summary = v
		default:
			m := protowire.ConsumeFieldValue(num, typ, data)
			if m < 0 {
				return FlowEvent{}, protowire.ParseError(m)
			}
			data = data[m:]
		}
	}
	return f, nil
}

func decodeHubbleIP(data []byte) (src, dst string) {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return src, dst
		}
		data = data[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return src, dst
			}
			data = data[m:]
			src = v
		case num == 2 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return src, dst
			}
			data = data[m:]
			dst = v
		default:
			m := protowire.ConsumeFieldValue(num, typ, data)
			if m < 0 {
				return src, dst
			}
			data = data[m:]
		}
	}
	return src, dst
}

func decodeHubbleEndpoint(data []byte) FlowEndpoint {
	var ep FlowEndpoint
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return ep
		}
		data = data[n:]
		switch {
		case num == 3 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return ep
			}
			data = data[m:]
			ep.Namespace = v
		case num == 4 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return ep
			}
			data = data[m:]
			ep.Labels = append(ep.Labels, v)
		case num == 5 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return ep
			}
			data = data[m:]
			ep.PodName = v
		case num == 7 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return ep
			}
			data = data[m:]
			if ep.Workload == "" {
				ep.Workload = decodeWorkloadName(v)
			}
		default:
			m := protowire.ConsumeFieldValue(num, typ, data)
			if m < 0 {
				return ep
			}
			data = data[m:]
		}
	}
	return ep
}

func decodeWorkloadName(data []byte) string {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return ""
		}
		data = data[n:]
		if num == 1 && typ == protowire.BytesType {
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return ""
			}
			return v
		}
		m := protowire.ConsumeFieldValue(num, typ, data)
		if m < 0 {
			return ""
		}
		data = data[m:]
	}
	return ""
}

func decodeHubbleL4(data []byte) *FlowL4 {
	var l4 FlowL4
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return &l4
		}
		data = data[n:]
		if num == 1 && typ == protowire.BytesType {
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return &l4
			}
			data = data[m:]
			l4.Protocol = "TCP"
			decodeHubbleTCP(v, &l4)
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, data)
		if m < 0 {
			return &l4
		}
		data = data[m:]
	}
	return &l4
}

func decodeHubbleTCP(data []byte, l4 *FlowL4) {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return
		}
		data = data[n:]
		switch {
		case num == 1 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(data)
			if m < 0 {
				return
			}
			data = data[m:]
			l4.SourcePort = clampUint32(v)
		case num == 2 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(data)
			if m < 0 {
				return
			}
			data = data[m:]
			l4.DestinationPort = clampUint32(v)
		case num == 3 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return
			}
			data = data[m:]
			l4.TCPFlags = decodeHubbleTCPFlags(v)
		default:
			m := protowire.ConsumeFieldValue(num, typ, data)
			if m < 0 {
				return
			}
			data = data[m:]
		}
	}
}

func decodeHubbleTCPFlags(data []byte) *FlowTCPFlags {
	flags := &FlowTCPFlags{}
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return flags
		}
		data = data[n:]
		if typ == protowire.VarintType {
			v, m := protowire.ConsumeVarint(data)
			if m < 0 {
				return flags
			}
			data = data[m:]
			set := v != 0
			switch num {
			case 1:
				flags.FIN = set
			case 2:
				flags.SYN = set
			case 3:
				flags.RST = set
			case 4:
				flags.PSH = set
			case 5:
				flags.ACK = set
			}
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, data)
		if m < 0 {
			return flags
		}
		data = data[m:]
	}
	return flags
}

func decodeHubbleL7(data []byte) *FlowL7 {
	l7 := &FlowL7{}
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return l7
		}
		data = data[n:]
		switch {
		case num == 100 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return l7
			}
			data = data[m:]
			l7.Type = "DNS"
			l7.DNS = decodeHubbleDNS(v)
		case num == 101 && typ == protowire.BytesType:
			v, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return l7
			}
			data = data[m:]
			l7.Type = "HTTP"
			l7.HTTP = decodeHubbleHTTP(v)
		default:
			m := protowire.ConsumeFieldValue(num, typ, data)
			if m < 0 {
				return l7
			}
			data = data[m:]
		}
	}
	return l7
}

func decodeHubbleDNS(data []byte) *FlowDNS {
	dns := &FlowDNS{}
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return dns
		}
		data = data[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return dns
			}
			data = data[m:]
			dns.Query = v
		case num == 4 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(data)
			if m < 0 {
				return dns
			}
			data = data[m:]
			dns.RCode = clampUint32(v)
		case num == 5 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return dns
			}
			data = data[m:]
			dns.QTypes = append(dns.QTypes, v)
		default:
			m := protowire.ConsumeFieldValue(num, typ, data)
			if m < 0 {
				return dns
			}
			data = data[m:]
		}
	}
	return dns
}

func decodeHubbleHTTP(data []byte) *FlowHTTP {
	hp := &FlowHTTP{}
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return hp
		}
		data = data[n:]
		switch {
		case num == 1 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(data)
			if m < 0 {
				return hp
			}
			data = data[m:]
			hp.Code = clampUint32(v)
		case num == 2 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return hp
			}
			data = data[m:]
			hp.Method = v
		case num == 3 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return hp
			}
			data = data[m:]
			hp.URL = v
		case num == 4 && typ == protowire.BytesType:
			v, m := protowire.ConsumeString(data)
			if m < 0 {
				return hp
			}
			data = data[m:]
			hp.Protocol = v
		default:
			m := protowire.ConsumeFieldValue(num, typ, data)
			if m < 0 {
				return hp
			}
			data = data[m:]
		}
	}
	return hp
}

func clampUint32(v uint64) uint32 {
	if v > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(v)
}

func clampInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

func encodeProtoTimestamp(t time.Time) []byte {
	u := t.UTC()
	var b []byte
	if sec := u.Unix(); sec > 0 {
		b = protowire.AppendTag(b, 1, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(sec))
	}
	if nanos := u.Nanosecond(); nanos > 0 {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, uint64(nanos))
	}
	return b
}

func decodeProtoTimestamp(data []byte) time.Time {
	var sec int64
	var nanos int64
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return time.Time{}
		}
		data = data[n:]
		if typ == protowire.VarintType {
			v, m := protowire.ConsumeVarint(data)
			if m < 0 {
				return time.Time{}
			}
			data = data[m:]
			switch num {
			case 1:
				sec = clampInt64(v)
			case 2:
				nanos = clampInt64(v)
			}
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, data)
		if m < 0 {
			return time.Time{}
		}
		data = data[m:]
	}
	if sec == 0 && nanos == 0 {
		return time.Time{}
	}
	return time.Unix(sec, nanos).UTC()
}

func verdictToProto(v FlowVerdict) uint64 {
	switch v {
	case FlowVerdictForwarded:
		return 1
	case FlowVerdictDropped:
		return 2
	case FlowVerdictError:
		return 3
	case FlowVerdictAudit:
		return 4
	case FlowVerdictRedirected:
		return 5
	default:
		return 0
	}
}

func verdictFromProto(v uint64) FlowVerdict {
	switch v {
	case 1:
		return FlowVerdictForwarded
	case 2:
		return FlowVerdictDropped
	case 3:
		return FlowVerdictError
	case 4:
		return FlowVerdictAudit
	case 5:
		return FlowVerdictRedirected
	default:
		return FlowVerdictUnknown
	}
}
