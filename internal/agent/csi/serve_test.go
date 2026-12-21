package csi

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	csi "github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// The agent before this one left its socket behind and the scratch of a volume it unmounted. The new agent serves on
// the same path, without that scratch, until its context ends.
func TestServeAfterARestart(t *testing.T) {
	e := newEnv(t)
	socket := filepath.Join(t.TempDir(), "csi.sock")
	old, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	old.(*net.UnixListener).SetUnlinkOnClose(false)
	old.Close()
	if err := os.MkdirAll(e.scratch("pod-gone"), 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- e.srv.Serve(ctx, socket) }()

	conn, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	callCtx, callCancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer callCancel()
	info, err := csi.NewIdentityClient(conn).GetPluginInfo(callCtx, &csi.GetPluginInfoRequest{}, grpc.WaitForReady(true))
	if err != nil {
		select {
		case err := <-served:
			t.Fatalf("Serve returned %v", err)
		default:
		}
		t.Fatalf("GetPluginInfo: %v", err)
	}
	if info.GetName() != DriverName || info.GetVendorVersion() != "test" {
		t.Errorf("GetPluginInfo = %v", info)
	}
	if n, err := csi.NewNodeClient(conn).NodeGetInfo(callCtx, &csi.NodeGetInfoRequest{}); err != nil || n.GetNodeId() != node {
		t.Errorf("NodeGetInfo = %v, %v", n, err)
	}
	e.wantNoScratch("pod-gone")

	cancel()
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("Serve after its context ended = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve still running after its context ended")
	}
}
