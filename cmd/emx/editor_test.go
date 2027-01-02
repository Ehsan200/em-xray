package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/internal/paths"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
)

type editDaemon struct {
	emxv1.UnimplementedDaemonServer
	saved string
}

func (*editDaemon) Ping(context.Context, *emxv1.PingRequest) (*emxv1.PingReply, error) {
	return &emxv1.PingReply{}, nil
}

func (*editDaemon) InboundGetConfig(context.Context, *emxv1.IdRequest) (*emxv1.ConfigReply, error) {
	return &emxv1.ConfigReply{Json: `{"Path": "/"}`}, nil
}

func (d *editDaemon) InboundSetConfig(_ context.Context, r *emxv1.SetConfigRequest) (*emxv1.InboundReply, error) {
	d.saved = r.Json
	return &emxv1.InboundReply{Inbound: &emxv1.InboundInfo{Id: r.Id, Name: "x"}}, nil
}

func (*editDaemon) EntryGetConfig(context.Context, *emxv1.IdRequest) (*emxv1.ConfigReply, error) {
	return &emxv1.ConfigReply{Json: `{"Path": "/"}`}, nil
}

func (d *editDaemon) EntrySetConfig(_ context.Context, r *emxv1.SetConfigRequest) (*emxv1.EntryReply, error) {
	d.saved = r.Json
	return &emxv1.EntryReply{Entry: &emxv1.EntryInfo{Id: r.Id, Name: "x"}}, nil
}

// People take longer in an editor than a daemon call may: the edit must still
// be saved.
func TestEditOutlivesClientTimeout(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root uses a fixed socket path")
	}
	run, err := os.MkdirTemp("/tmp", "emx-edit") // unix socket paths are short
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(run)
	t.Setenv("XDG_RUNTIME_DIR", run)
	t.Setenv(userScopeEnv, "1")
	sock := paths.Default().Socket()
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	d := &editDaemon{}
	gs := grpc.NewServer()
	emxv1.RegisterDaemonServer(gs, d)
	go gs.Serve(ln)
	defer gs.Stop()

	old := clientTimeout
	clientTimeout = 500 * time.Millisecond
	defer func() { clientTimeout = old }()
	editor := filepath.Join(run, "slow-editor")
	if err := os.WriteFile(editor, []byte("#!/bin/sh\nsleep 1\nprintf '{\"Path\": \"/new/\"}' > \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VISUAL", editor)

	for name, cmd := range map[string]*cobra.Command{"inbound": inboundEditCmd(), "entry": entryEditCmd()} {
		d.saved = ""
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"2"})
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !strings.Contains(d.saved, "/new/") || !strings.Contains(out.String(), "updated") {
			t.Fatalf("%s: saved %q, printed %q", name, d.saved, out.String())
		}
	}
}

func TestNeedsHost(t *testing.T) {
	for _, c := range []struct {
		link, listen string
		want         bool
	}{
		{"vless://u@SERVER_IP:443", "0.0.0.0", true},
		{"vless://u@203.0.113.7:443", "0.0.0.0", false},
		{"socks://SERVER_IP:1080", "127.0.0.1", false}, // only for this server
		{"", "0.0.0.0", false},
	} {
		if got := needsHost(&emxv1.InboundInfo{ShareLink: c.link, Listen: c.listen}); got != c.want {
			t.Errorf("needsHost(%q, %q) = %v", c.link, c.listen, got)
		}
	}
}
