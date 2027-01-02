package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"google.golang.org/grpc"
)

// cleanDaemon fails addresses per entry: works[id][addr] is the latency.
type cleanDaemon struct {
	emxv1.DaemonClient
	works map[uint32]map[string]int32
	calls []*emxv1.TestRequest
}

func (d *cleanDaemon) Test(_ context.Context, req *emxv1.TestRequest, _ ...grpc.CallOption) (*emxv1.TestReply, error) {
	d.calls = append(d.calls, req)
	var reply emxv1.TestReply
	for _, a := range req.Addresses {
		r := &emxv1.TestResult{Name: a, LatencyMs: d.works[req.Id][a]}
		if r.LatencyMs == 0 {
			r.Error = "timeout"
		}
		reply.Results = append(reply.Results, r)
	}
	return &reply, nil
}

func someAddrs(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("104.16.%d.1", i)
	}
	return out
}

func quiet(string) {}

// Testing goes on past batches where nothing works, and ends once there is
// enough to choose from.
func TestTestCleanStopsWhenEnough(t *testing.T) {
	addrs := someAddrs(4 * cleanBatch)
	works := map[string]int32{}
	for i, a := range addrs[cleanBatch : 2*cleanBatch] {
		works[a] = int32(100 + i)
	}
	d := &cleanDaemon{works: map[uint32]map[string]int32{1: works}}
	main := cleanTarget{id: 1, name: "a", o: scanOpts{entryID: 1, via: "vpn:office"}}
	good, _ := testClean(context.Background(), d, []cleanTarget{main}, addrs, cleanQuick, quiet)
	if len(good) != cleanBatch || good[0].addr != addrs[cleanBatch] {
		t.Errorf("%d good, first %+v", len(good), good[:min(1, len(good))])
	}
	// Two batches and the finalists.
	if len(d.calls) != 3 || d.calls[0].Via != "vpn:office" {
		t.Errorf("%d calls, want 3 by the entry's own way out", len(d.calls))
	}

	d = &cleanDaemon{}
	good, why := testClean(context.Background(), d, []cleanTarget{main}, addrs, cleanQuick, quiet)
	if len(good) != 0 || why != "timeout" || len(d.calls) != 4 {
		t.Errorf("good %v, why %q after %d calls", good, why, len(d.calls))
	}
}

// With several entries the address that serves the most of them leads, even
// when another is quicker for one.
func TestTestCleanRanksByEntriesServed(t *testing.T) {
	d := &cleanDaemon{works: map[uint32]map[string]int32{
		1: {"104.16.0.1": 50, "104.16.1.1": 90, "104.16.2.1": 80},
		2: {"104.16.1.1": 70, "104.16.2.1": 200},
	}}
	targets := []cleanTarget{
		{id: 1, name: "a", addr: "104.16.0.1", o: scanOpts{entryID: 1}},
		{id: 2, name: "b", addr: "x.example.com", o: scanOpts{entryID: 2}},
	}
	good, _ := testClean(context.Background(), d, targets, someAddrs(4), cleanThorough, quiet)
	var got []string
	for _, a := range good {
		got = append(got, a.addr)
	}
	if !slices.Equal(got, []string{"104.16.1.1", "104.16.2.1", "104.16.0.1"}) {
		t.Errorf("order %v", got)
	}
	if !d.calls[0].Download {
		t.Error("a thorough test must download")
	}
	if desc := cleanDesc(targets, good[0], false); !strings.Contains(desc, "90ms") || !strings.Contains(desc, "all 2") {
		t.Errorf("best: %q", desc)
	}
	if desc := cleanDesc(targets, good[2], false); !strings.Contains(desc, "only a") || !strings.Contains(desc, "in use by a") {
		t.Errorf("last: %q", desc)
	}
}

func TestTestCleanStopped(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	d := &cleanDaemon{works: map[uint32]map[string]int32{1: {"104.16.0.1": 50}}}
	good, _ := testClean(ctx, d, []cleanTarget{{id: 1, o: scanOpts{entryID: 1}}}, someAddrs(3*cleanBatch), cleanQuick, func(l string) {
		if strings.Contains(l, "1 work") {
			stop()
		}
	})
	if len(good) != 1 || len(d.calls) != 1 {
		t.Errorf("%d good after %d calls, want what the first batch found", len(good), len(d.calls))
	}
}

func TestParseAddresses(t *testing.T) {
	ips, names, err := parseAddresses("104.16.0.1, 104.17.0.0/30\nwww.example.com 2606:4700::1111", 443)
	if err != nil || len(ips) != 5 || !slices.Equal(names, []string{"www.example.com", "2606:4700::1111"}) {
		t.Errorf("ips %v names %v err %v", ips, names, err)
	}
	for _, bad := range []string{"", " , ", "104.16.0", "nonsense", "10.0.0.1", "104.16.0.1:443"} {
		if _, _, err := parseAddresses(bad, 443); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestCleanStateSurvives(t *testing.T) {
	old, file := cleanFile, filepath.Join(t.TempDir(), "state", "clean.json")
	cleanFile = func() string { return file }
	t.Cleanup(func() { cleanFile = old })
	st := loadClean()
	st.Full = fullScan{Port: 2087, Rate: 7000, Out: "/x/out.json"}
	storeClean(st)
	saveClean("", []cleanAddr{{addr: "1.0.0.1"}, {addr: "1.0.0.2"}})
	saveClean("none", []cleanAddr{{addr: "1.0.0.3"}, {addr: "1.0.0.1"}})
	saveClean("vpn:office", []cleanAddr{{addr: "1.0.0.9"}})
	got := loadClean()
	if a := got.ByVia[""]; !slices.Equal(a.Addrs, []string{"1.0.0.3", "1.0.0.1", "1.0.0.2"}) || time.Since(a.At) > time.Minute {
		t.Errorf("saved %+v", a)
	}
	if got.Full != st.Full || len(got.ByVia["vpn:office"].Addrs) != 1 {
		t.Errorf("state %+v", got)
	}
}

func TestOfferShowsEveryWay(t *testing.T) {
	var good []cleanAddr
	for i := range 20 {
		good = append(good, cleanAddr{fmt.Sprintf("104.16.%d.1", i), "none", map[uint32]int32{1: int32(10 + i)}})
	}
	good = append(good, cleanAddr{"104.17.0.1", "vpn:office", map[uint32]int32{1: 300}})
	got := offer(good, 2)
	if last := got[len(got)-1]; last.via != "vpn:office" || len(got) != cleanOffered/2+1 {
		t.Errorf("%d offered, last %+v", len(got), last)
	}
	target := []cleanTarget{{id: 1, name: "a", addr: "104.17.0.1", via: "none"}}
	if d := cleanDesc(target, got[len(got)-1], true); !strings.Contains(d, "by vpn:office") || strings.Contains(d, "in use") {
		t.Errorf("same address by another way: %q", d)
	}
	if f := wayFile("/x/cf.json", "vpn:office", true); f != "/x/cf-office.json" || wayFile("/x/cf.json", "none", true) != "/x/cf.json" {
		t.Errorf("file %q", f)
	}
}

func TestFindLists(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"all_ips":    "93.114.64.0/23\r\n95.214.178.0/23\n25.129.196.0/23\n",
		"cf.json":    "[\n{\"ip\":\"104.16.0.1\",\"ports\":[{\"port\":2087}]}\n]\n",
		"other.json": `{"name":"x"}`,
		"notes.txt":  "call the office\n",
		"empty":      "",
		".hidden":    "104.16.0.1\n",
		"script.py":  "104.16.0.1\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	used := filepath.Join(dir, "cf.json")
	files, descs := findLists([]string{used, filepath.Join(dir, "gone")}, []string{dir, dir})
	if len(files) != 2 || files[0] != used || filepath.Base(files[1]) != "all_ips" {
		t.Fatalf("files %v", files)
	}
	if descs[1] != "list, 1536 addresses" || descs[0] != "scan result, 1 addresses" {
		t.Errorf("descriptions %q", descs)
	}
}
