package processv1_test

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/faberops/faber/internal/engine/sandbox/processv1"
)

func TestProtoWireCompatibility(t *testing.T) {
	req := processv1.NewStartRequest(&processv1.ProcessConfig{
		Command: []string{"git", "log", "-n", "5"},
		EnvVars: map[string]string{"FOO": "bar"},
		Cwd:     "/workspace",
	})
	raw, err := proto.Marshal(req)
	if err != nil {
		t.Fatalf("marshal StartRequest: %v", err)
	}
	// Field 1 (config) must be length-delimited wire type (tag 1, BytesType).
	num, typ, _ := protowire.ConsumeTag(raw)
	if num != 1 || typ != protowire.BytesType {
		t.Fatalf("unexpected wire tag: num=%d typ=%v", num, typ)
	}

	decoded := new(processv1.StartRequest)
	if err := proto.Unmarshal(raw, decoded); err != nil {
		t.Fatalf("unmarshal StartRequest: %v", err)
	}
	cfg := decoded.GetConfig()
	if cfg == nil || len(cfg.Command) != 4 || cfg.Command[0] != "git" || cfg.Cwd != "/workspace" || cfg.EnvVars["FOO"] != "bar" {
		t.Fatalf("decoded config mismatch: %+v", cfg)
	}

	// Verify StartResponse oneof variants round-trip cleanly.
	cases := []*processv1.StartResponse{
		processv1.NewStartResponseInit(42),
		processv1.NewStartResponseStdout([]byte("hello\n")),
		processv1.NewStartResponseStderr([]byte("warn\n")),
		processv1.NewStartResponseExit(7),
	}
	for i, orig := range cases {
		b, err := proto.Marshal(orig)
		if err != nil {
			t.Fatalf("case %d marshal: %v", i, err)
		}
		got := new(processv1.StartResponse)
		if err := proto.Unmarshal(b, got); err != nil {
			t.Fatalf("case %d unmarshal: %v", i, err)
		}
		if got.EventKind() != orig.EventKind() {
			t.Fatalf("case %d kind = %v, want %v", i, got.EventKind(), orig.EventKind())
		}
	}
}

type fakeProcessServer struct {
	gotSignal processv1.Signal
}

func (f *fakeProcessServer) Start(req *processv1.StartRequest, stream grpc.ServerStreamingServer[processv1.StartResponse]) error {
	if err := stream.Send(processv1.NewStartResponseInit(99)); err != nil {
		return err
	}
	if err := stream.Send(processv1.NewStartResponseStdout([]byte("out:" + req.GetConfig().Command[0]))); err != nil {
		return err
	}
	if err := stream.Send(processv1.NewStartResponseStderr([]byte("err:ok"))); err != nil {
		return err
	}
	return stream.Send(processv1.NewStartResponseExit(0))
}

func (f *fakeProcessServer) Execute(_ context.Context, req *processv1.ExecuteRequest) (*processv1.ExecuteResponse, error) {
	return processv1.NewExecuteResponse(0, []byte(req.GetConfig().Cwd), nil), nil
}

func (f *fakeProcessServer) SendSignal(_ context.Context, req *processv1.SendSignalRequest) (*processv1.SendSignalResponse, error) {
	f.gotSignal = req.GetSignal()
	return &processv1.SendSignalResponse{}, nil
}

func TestGRPCProcessServiceStreaming(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() {
		if closeErr := lis.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			t.Errorf("close listener: %v", closeErr)
		}
	}()

	impl := &fakeProcessServer{}
	srv := grpc.NewServer()
	processv1.RegisterProcessServiceServer(srv, impl)
	go func() {
		if serveErr := srv.Serve(lis); serveErr != nil && !errors.Is(serveErr, grpc.ErrServerStopped) {
			t.Errorf("grpc serve: %v", serveErr)
		}
	}()
	defer srv.Stop()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc dial: %v", err)
	}
	defer func() {
		if closeErr := conn.Close(); closeErr != nil {
			t.Errorf("close grpc conn: %v", closeErr)
		}
	}()

	client := processv1.NewProcessServiceClient(conn)
	stream, err := client.Start(context.Background(), processv1.NewStartRequest(&processv1.ProcessConfig{
		Command: []string{"echo"},
		Cwd:     "/workspace",
	}))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	var gotPID, gotExit int32
	var gotOut, gotErr string
	for {
		msg, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			t.Fatalf("Recv: %v", recvErr)
		}
		switch msg.EventKind() {
		case processv1.StartEventInit:
			gotPID = msg.GetProcessID()
		case processv1.StartEventStdout:
			gotOut += string(msg.GetStdout())
		case processv1.StartEventStderr:
			gotErr += string(msg.GetStderr())
		case processv1.StartEventExit:
			gotExit = msg.GetExitCode()
		}
	}
	if gotPID != 99 || gotExit != 0 || gotOut != "out:echo" || gotErr != "err:ok" {
		t.Fatalf("unexpected stream output: pid=%d exit=%d out=%q err=%q", gotPID, gotExit, gotOut, gotErr)
	}

	if _, err := client.SendSignal(context.Background(), processv1.NewSendSignalRequest(99, processv1.SignalSIGTERM)); err != nil {
		t.Fatalf("SendSignal: %v", err)
	}
	if impl.gotSignal != processv1.SignalSIGTERM {
		t.Fatalf("signal = %v, want SIGTERM", impl.gotSignal)
	}
}
