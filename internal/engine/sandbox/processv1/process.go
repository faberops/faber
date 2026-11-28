// Package processv1 provides protobuf3 wire-compatible types and gRPC client
// and server bindings for sandboxd's process.v1.ProcessService (KEP-539.2,
// kubernetes-sigs/agent-sandbox v1.0.12).
package processv1

import (
	"context"
	"fmt"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// Signal mirrors process.v1.Signal enum values.
type Signal int32

const (
	// SignalUnspecified is the zero signal value.
	SignalUnspecified Signal = 0
	// SignalSIGINT sends POSIX SIGINT (2).
	SignalSIGINT Signal = 2
	// SignalSIGKILL sends POSIX SIGKILL (9).
	SignalSIGKILL Signal = 9
	// SignalSIGTERM sends POSIX SIGTERM (15).
	SignalSIGTERM Signal = 15
)

const (
	// MethodStart is the full gRPC method name for ProcessService.Start.
	MethodStart = "/process.v1.ProcessService/Start"
	// MethodExecute is the full gRPC method name for ProcessService.Execute.
	MethodExecute = "/process.v1.ProcessService/Execute"
	// MethodSendSignal is the full gRPC method name for ProcessService.SendSignal.
	MethodSendSignal = "/process.v1.ProcessService/SendSignal"
)

var (
	descOnce               sync.Once
	processConfigDesc      protoreflect.MessageDescriptor
	startRequestDesc       protoreflect.MessageDescriptor
	initEventDesc          protoreflect.MessageDescriptor
	exitEventDesc          protoreflect.MessageDescriptor
	startResponseDesc      protoreflect.MessageDescriptor
	executeRequestDesc     protoreflect.MessageDescriptor
	executeResponseDesc    protoreflect.MessageDescriptor
	sendSignalRequestDesc  protoreflect.MessageDescriptor
	sendSignalResponseDesc protoreflect.MessageDescriptor
)

func initDescriptors() {
	descOnce.Do(func() {
		fileProto := buildFileDescriptorProto()
		fd, err := protodesc.NewFile(fileProto, nil)
		if err != nil {
			panic(fmt.Sprintf("processv1: build file descriptor: %v", err))
		}
		msgs := fd.Messages()
		processConfigDesc = msgs.ByName("ProcessConfig")
		startRequestDesc = msgs.ByName("StartRequest")
		initEventDesc = msgs.ByName("InitEvent")
		exitEventDesc = msgs.ByName("ExitEvent")
		startResponseDesc = msgs.ByName("StartResponse")
		executeRequestDesc = msgs.ByName("ExecuteRequest")
		executeResponseDesc = msgs.ByName("ExecuteResponse")
		sendSignalRequestDesc = msgs.ByName("SendSignalRequest")
		sendSignalResponseDesc = msgs.ByName("SendSignalResponse")
	})
}

func buildFileDescriptorProto() *descriptorpb.FileDescriptorProto {
	opt := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL
	rep := descriptorpb.FieldDescriptorProto_LABEL_REPEATED

	tString := descriptorpb.FieldDescriptorProto_TYPE_STRING
	tBytes := descriptorpb.FieldDescriptorProto_TYPE_BYTES
	tInt32 := descriptorpb.FieldDescriptorProto_TYPE_INT32
	tUint32 := descriptorpb.FieldDescriptorProto_TYPE_UINT32
	tMsg := descriptorpb.FieldDescriptorProto_TYPE_MESSAGE
	tEnum := descriptorpb.FieldDescriptorProto_TYPE_ENUM

	zero := int32(0)
	proto3Opt := true
	mapEntry := true

	return &descriptorpb.FileDescriptorProto{
		Name:    proto.String("process/v1/process.proto"),
		Package: proto.String("process.v1"),
		Syntax:  proto.String("proto3"),
		EnumType: []*descriptorpb.EnumDescriptorProto{
			{
				Name: proto.String("Signal"),
				Value: []*descriptorpb.EnumValueDescriptorProto{
					{Name: proto.String("SIGNAL_UNSPECIFIED"), Number: proto.Int32(0)},
					{Name: proto.String("SIGNAL_SIGINT"), Number: proto.Int32(2)},
					{Name: proto.String("SIGNAL_SIGKILL"), Number: proto.Int32(9)},
					{Name: proto.String("SIGNAL_SIGTERM"), Number: proto.Int32(15)},
				},
			},
		},
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: proto.String("PTY"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{Name: proto.String("cols"), Number: proto.Int32(1), Label: &opt, Type: &tUint32},
					{Name: proto.String("rows"), Number: proto.Int32(2), Label: &opt, Type: &tUint32},
				},
			},
			{
				Name: proto.String("ProcessConfig"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{Name: proto.String("command"), Number: proto.Int32(1), Label: &rep, Type: &tString},
					{
						Name:     proto.String("env_vars"),
						Number:   proto.Int32(2),
						Label:    &rep,
						Type:     &tMsg,
						TypeName: proto.String(".process.v1.ProcessConfig.EnvVarsEntry"),
					},
					{
						Name:           proto.String("cwd"),
						Number:         proto.Int32(3),
						Label:          &opt,
						Type:           &tString,
						OneofIndex:     &zero,
						Proto3Optional: &proto3Opt,
					},
				},
				NestedType: []*descriptorpb.DescriptorProto{
					{
						Name:    proto.String("EnvVarsEntry"),
						Options: &descriptorpb.MessageOptions{MapEntry: &mapEntry},
						Field: []*descriptorpb.FieldDescriptorProto{
							{Name: proto.String("key"), Number: proto.Int32(1), Label: &opt, Type: &tString},
							{Name: proto.String("value"), Number: proto.Int32(2), Label: &opt, Type: &tString},
						},
					},
				},
				OneofDecl: []*descriptorpb.OneofDescriptorProto{
					{Name: proto.String("_cwd")},
				},
			},
			{
				Name: proto.String("StartRequest"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{Name: proto.String("config"), Number: proto.Int32(1), Label: &opt, Type: &tMsg, TypeName: proto.String(".process.v1.ProcessConfig")},
					{
						Name:           proto.String("pty"),
						Number:         proto.Int32(2),
						Label:          &opt,
						Type:           &tMsg,
						TypeName:       proto.String(".process.v1.PTY"),
						OneofIndex:     &zero,
						Proto3Optional: &proto3Opt,
					},
				},
				OneofDecl: []*descriptorpb.OneofDescriptorProto{
					{Name: proto.String("_pty")},
				},
			},
			{
				Name: proto.String("InitEvent"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{Name: proto.String("process_id"), Number: proto.Int32(1), Label: &opt, Type: &tInt32},
				},
			},
			{
				Name: proto.String("ExitEvent"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{Name: proto.String("exit_code"), Number: proto.Int32(1), Label: &opt, Type: &tInt32},
				},
			},
			{
				Name: proto.String("StartResponse"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{Name: proto.String("init"), Number: proto.Int32(1), Label: &opt, Type: &tMsg, TypeName: proto.String(".process.v1.InitEvent"), OneofIndex: &zero},
					{Name: proto.String("stdout"), Number: proto.Int32(2), Label: &opt, Type: &tBytes, OneofIndex: &zero},
					{Name: proto.String("stderr"), Number: proto.Int32(3), Label: &opt, Type: &tBytes, OneofIndex: &zero},
					{Name: proto.String("exit"), Number: proto.Int32(4), Label: &opt, Type: &tMsg, TypeName: proto.String(".process.v1.ExitEvent"), OneofIndex: &zero},
				},
				OneofDecl: []*descriptorpb.OneofDescriptorProto{
					{Name: proto.String("event")},
				},
			},
			{
				Name: proto.String("ExecuteRequest"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{Name: proto.String("config"), Number: proto.Int32(1), Label: &opt, Type: &tMsg, TypeName: proto.String(".process.v1.ProcessConfig")},
				},
			},
			{
				Name: proto.String("ExecuteResponse"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{Name: proto.String("exit_code"), Number: proto.Int32(1), Label: &opt, Type: &tInt32},
					{Name: proto.String("stdout"), Number: proto.Int32(2), Label: &opt, Type: &tBytes},
					{Name: proto.String("stderr"), Number: proto.Int32(3), Label: &opt, Type: &tBytes},
				},
			},
			{
				Name: proto.String("SendSignalRequest"),
				Field: []*descriptorpb.FieldDescriptorProto{
					{Name: proto.String("process_id"), Number: proto.Int32(1), Label: &opt, Type: &tInt32},
					{Name: proto.String("signal"), Number: proto.Int32(2), Label: &opt, Type: &tEnum, TypeName: proto.String(".process.v1.Signal")},
				},
			},
			{
				Name: proto.String("SendSignalResponse"),
			},
		},
	}
}

// ProcessConfig describes a command, environment variables and working directory.
type ProcessConfig struct {
	Command []string
	EnvVars map[string]string
	Cwd     string
}

func (c *ProcessConfig) toDynamic() *dynamicpb.Message {
	initDescriptors()
	m := dynamicpb.NewMessage(processConfigDesc)
	if c == nil {
		return m
	}
	if len(c.Command) > 0 {
		list := m.Mutable(processConfigDesc.Fields().ByNumber(1)).List()
		for _, arg := range c.Command {
			list.Append(protoreflect.ValueOfString(arg))
		}
	}
	if len(c.EnvVars) > 0 {
		mp := m.Mutable(processConfigDesc.Fields().ByNumber(2)).Map()
		for k, v := range c.EnvVars {
			mp.Set(protoreflect.ValueOfString(k).MapKey(), protoreflect.ValueOfString(v))
		}
	}
	if c.Cwd != "" {
		m.Set(processConfigDesc.Fields().ByNumber(3), protoreflect.ValueOfString(c.Cwd))
	}
	return m
}

func processConfigFromDynamic(m protoreflect.Message) *ProcessConfig {
	if !m.IsValid() {
		return nil
	}
	cfg := &ProcessConfig{}
	fields := m.Descriptor().Fields()
	if cmdList := m.Get(fields.ByNumber(1)).List(); cmdList.Len() > 0 {
		cfg.Command = make([]string, cmdList.Len())
		for i := range cmdList.Len() {
			cfg.Command[i] = cmdList.Get(i).String()
		}
	}
	if envMap := m.Get(fields.ByNumber(2)).Map(); envMap.Len() > 0 {
		cfg.EnvVars = make(map[string]string, envMap.Len())
		envMap.Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
			cfg.EnvVars[k.String()] = v.String()
			return true
		})
	}
	cwdField := fields.ByNumber(3)
	if m.Has(cwdField) {
		cfg.Cwd = m.Get(cwdField).String()
	}
	return cfg
}

// StartRequest wraps process.v1.StartRequest.
type StartRequest struct {
	msg *dynamicpb.Message
}

// NewStartRequest constructs a StartRequest with the given ProcessConfig.
func NewStartRequest(cfg *ProcessConfig) *StartRequest {
	initDescriptors()
	m := dynamicpb.NewMessage(startRequestDesc)
	if cfg != nil {
		m.Set(startRequestDesc.Fields().ByNumber(1), protoreflect.ValueOfMessage(cfg.toDynamic()))
	}
	return &StartRequest{msg: m}
}

// ProtoReflect implements protoreflect.ProtoMessage.
func (r *StartRequest) ProtoReflect() protoreflect.Message {
	initDescriptors()
	if r == nil {
		return dynamicpb.NewMessage(startRequestDesc).Type().Zero()
	}
	if r.msg == nil {
		r.msg = dynamicpb.NewMessage(startRequestDesc)
	}
	return r.msg
}

// GetConfig returns the decoded ProcessConfig from the StartRequest.
func (r *StartRequest) GetConfig() *ProcessConfig {
	if r == nil || r.msg == nil {
		return nil
	}
	f := startRequestDesc.Fields().ByNumber(1)
	if !r.msg.Has(f) {
		return nil
	}
	return processConfigFromDynamic(r.msg.Get(f).Message())
}

// StartEventKind identifies which oneof branch is set on a StartResponse.
type StartEventKind int

const (
	// StartEventUnknown indicates no event field is populated.
	StartEventUnknown StartEventKind = iota
	// StartEventInit carries the daemon-assigned process ID.
	StartEventInit
	// StartEventStdout carries a chunk of standard output bytes.
	StartEventStdout
	// StartEventStderr carries a chunk of standard error bytes.
	StartEventStderr
	// StartEventExit carries the terminal process exit code.
	StartEventExit
)

// StartResponse wraps process.v1.StartResponse.
type StartResponse struct {
	msg *dynamicpb.Message
}

// NewStartResponseInit builds a StartResponse carrying an InitEvent.
func NewStartResponseInit(processID int32) *StartResponse {
	initDescriptors()
	initMsg := dynamicpb.NewMessage(initEventDesc)
	initMsg.Set(initEventDesc.Fields().ByNumber(1), protoreflect.ValueOfInt32(processID))
	m := dynamicpb.NewMessage(startResponseDesc)
	m.Set(startResponseDesc.Fields().ByNumber(1), protoreflect.ValueOfMessage(initMsg))
	return &StartResponse{msg: m}
}

// NewStartResponseStdout builds a StartResponse carrying stdout bytes.
func NewStartResponseStdout(data []byte) *StartResponse {
	initDescriptors()
	m := dynamicpb.NewMessage(startResponseDesc)
	m.Set(startResponseDesc.Fields().ByNumber(2), protoreflect.ValueOfBytes(append([]byte(nil), data...)))
	return &StartResponse{msg: m}
}

// NewStartResponseStderr builds a StartResponse carrying stderr bytes.
func NewStartResponseStderr(data []byte) *StartResponse {
	initDescriptors()
	m := dynamicpb.NewMessage(startResponseDesc)
	m.Set(startResponseDesc.Fields().ByNumber(3), protoreflect.ValueOfBytes(append([]byte(nil), data...)))
	return &StartResponse{msg: m}
}

// NewStartResponseExit builds a StartResponse carrying an ExitEvent.
func NewStartResponseExit(exitCode int32) *StartResponse {
	initDescriptors()
	exitMsg := dynamicpb.NewMessage(exitEventDesc)
	exitMsg.Set(exitEventDesc.Fields().ByNumber(1), protoreflect.ValueOfInt32(exitCode))
	m := dynamicpb.NewMessage(startResponseDesc)
	m.Set(startResponseDesc.Fields().ByNumber(4), protoreflect.ValueOfMessage(exitMsg))
	return &StartResponse{msg: m}
}

// ProtoReflect implements protoreflect.ProtoMessage.
func (r *StartResponse) ProtoReflect() protoreflect.Message {
	initDescriptors()
	if r == nil {
		return dynamicpb.NewMessage(startResponseDesc).Type().Zero()
	}
	if r.msg == nil {
		r.msg = dynamicpb.NewMessage(startResponseDesc)
	}
	return r.msg
}

// EventKind reports which oneof branch is set on this StartResponse.
func (r *StartResponse) EventKind() StartEventKind {
	if r == nil || r.msg == nil {
		return StartEventUnknown
	}
	which := r.msg.WhichOneof(startResponseDesc.Oneofs().ByName("event"))
	if which == nil {
		return StartEventUnknown
	}
	switch which.Number() {
	case 1:
		return StartEventInit
	case 2:
		return StartEventStdout
	case 3:
		return StartEventStderr
	case 4:
		return StartEventExit
	default:
		return StartEventUnknown
	}
}

// GetProcessID returns the process ID when EventKind is StartEventInit.
func (r *StartResponse) GetProcessID() int32 {
	if r == nil || r.msg == nil {
		return 0
	}
	f := startResponseDesc.Fields().ByNumber(1)
	if !r.msg.Has(f) {
		return 0
	}
	return int32(r.msg.Get(f).Message().Get(initEventDesc.Fields().ByNumber(1)).Int()) // #nosec G115 -- proto field is int32
}

// GetStdout returns stdout bytes when EventKind is StartEventStdout.
func (r *StartResponse) GetStdout() []byte {
	if r == nil || r.msg == nil {
		return nil
	}
	f := startResponseDesc.Fields().ByNumber(2)
	if !r.msg.Has(f) {
		return nil
	}
	return append([]byte(nil), r.msg.Get(f).Bytes()...)
}

// GetStderr returns stderr bytes when EventKind is StartEventStderr.
func (r *StartResponse) GetStderr() []byte {
	if r == nil || r.msg == nil {
		return nil
	}
	f := startResponseDesc.Fields().ByNumber(3)
	if !r.msg.Has(f) {
		return nil
	}
	return append([]byte(nil), r.msg.Get(f).Bytes()...)
}

// GetExitCode returns the exit code when EventKind is StartEventExit.
func (r *StartResponse) GetExitCode() int32 {
	if r == nil || r.msg == nil {
		return 0
	}
	f := startResponseDesc.Fields().ByNumber(4)
	if !r.msg.Has(f) {
		return 0
	}
	return int32(r.msg.Get(f).Message().Get(exitEventDesc.Fields().ByNumber(1)).Int()) // #nosec G115 -- proto field is int32
}

// ExecuteRequest wraps process.v1.ExecuteRequest.
type ExecuteRequest struct {
	msg *dynamicpb.Message
}

// NewExecuteRequest constructs an ExecuteRequest with the given ProcessConfig.
func NewExecuteRequest(cfg *ProcessConfig) *ExecuteRequest {
	initDescriptors()
	m := dynamicpb.NewMessage(executeRequestDesc)
	if cfg != nil {
		m.Set(executeRequestDesc.Fields().ByNumber(1), protoreflect.ValueOfMessage(cfg.toDynamic()))
	}
	return &ExecuteRequest{msg: m}
}

// ProtoReflect implements protoreflect.ProtoMessage.
func (r *ExecuteRequest) ProtoReflect() protoreflect.Message {
	initDescriptors()
	if r == nil {
		return dynamicpb.NewMessage(executeRequestDesc).Type().Zero()
	}
	if r.msg == nil {
		r.msg = dynamicpb.NewMessage(executeRequestDesc)
	}
	return r.msg
}

// GetConfig returns the decoded ProcessConfig from ExecuteRequest.
func (r *ExecuteRequest) GetConfig() *ProcessConfig {
	if r == nil || r.msg == nil {
		return nil
	}
	f := executeRequestDesc.Fields().ByNumber(1)
	if !r.msg.Has(f) {
		return nil
	}
	return processConfigFromDynamic(r.msg.Get(f).Message())
}

// ExecuteResponse wraps process.v1.ExecuteResponse.
type ExecuteResponse struct {
	msg *dynamicpb.Message
}

// NewExecuteResponse builds an ExecuteResponse.
func NewExecuteResponse(exitCode int32, stdout, stderr []byte) *ExecuteResponse {
	initDescriptors()
	m := dynamicpb.NewMessage(executeResponseDesc)
	m.Set(executeResponseDesc.Fields().ByNumber(1), protoreflect.ValueOfInt32(exitCode))
	if len(stdout) > 0 {
		m.Set(executeResponseDesc.Fields().ByNumber(2), protoreflect.ValueOfBytes(append([]byte(nil), stdout...)))
	}
	if len(stderr) > 0 {
		m.Set(executeResponseDesc.Fields().ByNumber(3), protoreflect.ValueOfBytes(append([]byte(nil), stderr...)))
	}
	return &ExecuteResponse{msg: m}
}

// ProtoReflect implements protoreflect.ProtoMessage.
func (r *ExecuteResponse) ProtoReflect() protoreflect.Message {
	initDescriptors()
	if r == nil {
		return dynamicpb.NewMessage(executeResponseDesc).Type().Zero()
	}
	if r.msg == nil {
		r.msg = dynamicpb.NewMessage(executeResponseDesc)
	}
	return r.msg
}

// GetExitCode returns the exit code.
func (r *ExecuteResponse) GetExitCode() int32 {
	if r == nil || r.msg == nil {
		return 0
	}
	return int32(r.msg.Get(executeResponseDesc.Fields().ByNumber(1)).Int()) // #nosec G115 -- proto field is int32
}

// GetStdout returns stdout bytes.
func (r *ExecuteResponse) GetStdout() []byte {
	if r == nil || r.msg == nil {
		return nil
	}
	return append([]byte(nil), r.msg.Get(executeResponseDesc.Fields().ByNumber(2)).Bytes()...)
}

// GetStderr returns stderr bytes.
func (r *ExecuteResponse) GetStderr() []byte {
	if r == nil || r.msg == nil {
		return nil
	}
	return append([]byte(nil), r.msg.Get(executeResponseDesc.Fields().ByNumber(3)).Bytes()...)
}

// SendSignalRequest wraps process.v1.SendSignalRequest.
type SendSignalRequest struct {
	msg *dynamicpb.Message
}

// NewSendSignalRequest builds a SendSignalRequest.
func NewSendSignalRequest(processID int32, sig Signal) *SendSignalRequest {
	initDescriptors()
	m := dynamicpb.NewMessage(sendSignalRequestDesc)
	m.Set(sendSignalRequestDesc.Fields().ByNumber(1), protoreflect.ValueOfInt32(processID))
	m.Set(sendSignalRequestDesc.Fields().ByNumber(2), protoreflect.ValueOfEnum(protoreflect.EnumNumber(sig)))
	return &SendSignalRequest{msg: m}
}

// ProtoReflect implements protoreflect.ProtoMessage.
func (r *SendSignalRequest) ProtoReflect() protoreflect.Message {
	initDescriptors()
	if r == nil {
		return dynamicpb.NewMessage(sendSignalRequestDesc).Type().Zero()
	}
	if r.msg == nil {
		r.msg = dynamicpb.NewMessage(sendSignalRequestDesc)
	}
	return r.msg
}

// GetProcessID returns the target daemon process ID.
func (r *SendSignalRequest) GetProcessID() int32 {
	if r == nil || r.msg == nil {
		return 0
	}
	return int32(r.msg.Get(sendSignalRequestDesc.Fields().ByNumber(1)).Int()) // #nosec G115 -- proto field is int32
}

// GetSignal returns the requested POSIX signal.
func (r *SendSignalRequest) GetSignal() Signal {
	if r == nil || r.msg == nil {
		return SignalUnspecified
	}
	return Signal(r.msg.Get(sendSignalRequestDesc.Fields().ByNumber(2)).Enum())
}

// SendSignalResponse wraps process.v1.SendSignalResponse.
type SendSignalResponse struct {
	msg *dynamicpb.Message
}

// ProtoReflect implements protoreflect.ProtoMessage.
func (r *SendSignalResponse) ProtoReflect() protoreflect.Message {
	initDescriptors()
	if r == nil {
		return dynamicpb.NewMessage(sendSignalResponseDesc).Type().Zero()
	}
	if r.msg == nil {
		r.msg = dynamicpb.NewMessage(sendSignalResponseDesc)
	}
	return r.msg
}

// ProcessServiceClient is the gRPC client for process.v1.ProcessService.
type ProcessServiceClient interface {
	Start(ctx context.Context, in *StartRequest, opts ...grpc.CallOption) (grpc.ServerStreamingClient[StartResponse], error)
	Execute(ctx context.Context, in *ExecuteRequest, opts ...grpc.CallOption) (*ExecuteResponse, error)
	SendSignal(ctx context.Context, in *SendSignalRequest, opts ...grpc.CallOption) (*SendSignalResponse, error)
}

type processServiceClient struct {
	cc grpc.ClientConnInterface
}

// NewProcessServiceClient returns a ProcessServiceClient backed by cc.
func NewProcessServiceClient(cc grpc.ClientConnInterface) ProcessServiceClient {
	return &processServiceClient{cc: cc}
}

func (c *processServiceClient) Start(ctx context.Context, in *StartRequest, opts ...grpc.CallOption) (grpc.ServerStreamingClient[StartResponse], error) {
	stream, err := c.cc.NewStream(ctx, &ProcessServiceDesc.Streams[0], MethodStart, opts...)
	if err != nil {
		return nil, err
	}
	x := &grpc.GenericClientStream[StartRequest, StartResponse]{ClientStream: stream}
	if err := x.SendMsg(in); err != nil {
		return nil, err
	}
	if err := x.CloseSend(); err != nil {
		return nil, err
	}
	return x, nil
}

func (c *processServiceClient) Execute(ctx context.Context, in *ExecuteRequest, opts ...grpc.CallOption) (*ExecuteResponse, error) {
	out := new(ExecuteResponse)
	if err := c.cc.Invoke(ctx, MethodExecute, in, out, opts...); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *processServiceClient) SendSignal(ctx context.Context, in *SendSignalRequest, opts ...grpc.CallOption) (*SendSignalResponse, error) {
	out := new(SendSignalResponse)
	if err := c.cc.Invoke(ctx, MethodSendSignal, in, out, opts...); err != nil {
		return nil, err
	}
	return out, nil
}

// ProcessServiceServer is the server interface for process.v1.ProcessService.
type ProcessServiceServer interface {
	Start(*StartRequest, grpc.ServerStreamingServer[StartResponse]) error
	Execute(context.Context, *ExecuteRequest) (*ExecuteResponse, error)
	SendSignal(context.Context, *SendSignalRequest) (*SendSignalResponse, error)
}

// RegisterProcessServiceServer registers srv on s.
func RegisterProcessServiceServer(s grpc.ServiceRegistrar, srv ProcessServiceServer) {
	s.RegisterService(&ProcessServiceDesc, srv)
}

func startHandler(srv any, stream grpc.ServerStream) error {
	m := new(StartRequest)
	if err := stream.RecvMsg(m); err != nil {
		return err
	}
	impl, ok := srv.(ProcessServiceServer)
	if !ok {
		return fmt.Errorf("processv1: invalid server implementation %T", srv)
	}
	return impl.Start(m, &grpc.GenericServerStream[StartRequest, StartResponse]{ServerStream: stream})
}

func executeHandler(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
	in := new(ExecuteRequest)
	if err := dec(in); err != nil {
		return nil, err
	}
	impl, ok := srv.(ProcessServiceServer)
	if !ok {
		return nil, fmt.Errorf("processv1: invalid server implementation %T", srv)
	}
	if interceptor == nil {
		return impl.Execute(ctx, in)
	}
	info := &grpc.UnaryServerInfo{
		Server:     srv,
		FullMethod: MethodExecute,
	}
	handler := func(ctx context.Context, req any) (any, error) {
		execReq, ok := req.(*ExecuteRequest)
		if !ok {
			return nil, fmt.Errorf("processv1: invalid ExecuteRequest %T", req)
		}
		return impl.Execute(ctx, execReq)
	}
	return interceptor(ctx, in, info, handler)
}

func sendSignalHandler(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
	in := new(SendSignalRequest)
	if err := dec(in); err != nil {
		return nil, err
	}
	impl, ok := srv.(ProcessServiceServer)
	if !ok {
		return nil, fmt.Errorf("processv1: invalid server implementation %T", srv)
	}
	if interceptor == nil {
		return impl.SendSignal(ctx, in)
	}
	info := &grpc.UnaryServerInfo{
		Server:     srv,
		FullMethod: MethodSendSignal,
	}
	handler := func(ctx context.Context, req any) (any, error) {
		sigReq, ok := req.(*SendSignalRequest)
		if !ok {
			return nil, fmt.Errorf("processv1: invalid SendSignalRequest %T", req)
		}
		return impl.SendSignal(ctx, sigReq)
	}
	return interceptor(ctx, in, info, handler)
}

// ProcessServiceDesc is the gRPC ServiceDesc for process.v1.ProcessService.
var ProcessServiceDesc = grpc.ServiceDesc{
	ServiceName: "process.v1.ProcessService",
	HandlerType: (*ProcessServiceServer)(nil),
	Methods: []grpc.MethodDesc{
		{
			MethodName: "Execute",
			Handler:    executeHandler,
		},
		{
			MethodName: "SendSignal",
			Handler:    sendSignalHandler,
		},
	},
	Streams: []grpc.StreamDesc{
		{
			StreamName:    "Start",
			Handler:       startHandler,
			ServerStreams: true,
		},
	},
	Metadata: "process/v1/process.proto",
}
