package daemon

import (
	"context"
	"os"
	"sync"
	"time"

	emxv1 "github.com/ehsan200/em-xray/api/emxv1"
	"github.com/ehsan200/em-xray/core/xray"
	"github.com/ehsan200/em-xray/internal/selfupdate"
	"github.com/ehsan200/em-xray/internal/xraybin"
)

// buildVersion is set by the daemon binary at init via SetVersion so Ping can
// report it without a package cycle back to main.
var buildVersion = "dev"

// SetVersion records the emx build version for the Ping RPC.
func SetVersion(v string) { buildVersion = v }

// Server implements the gRPC Daemon service. It holds the store, supervisor and
// fetcher so later phases can add subscription/entry/winner RPCs.
type Server struct {
	emxv1.UnimplementedDaemonServer
	startTime time.Time
	store     *xray.Store
	sup       *Supervisor
	fetcher   *SubFetcher

	stopOnce sync.Once
	stop     chan struct{}

	pubMu     sync.Mutex
	pubLookup *publicIPLookup // latest public IP detection, for share-link hosts

	updMu     sync.Mutex
	latestVer string // newest release tag seen by the periodic update checker
}

// setLatest records the newest release tag the update checker found.
func (s *Server) setLatest(tag string) {
	s.updMu.Lock()
	s.latestVer = tag
	s.updMu.Unlock()
}

func (s *Server) latest() string {
	s.updMu.Lock()
	defer s.updMu.Unlock()
	return s.latestVer
}

func (s *Server) Ping(context.Context, *emxv1.PingRequest) (*emxv1.PingReply, error) {
	return &emxv1.PingReply{Version: buildVersion, XrayVersion: xraybin.Version()}, nil
}

func (s *Server) Status(context.Context, *emxv1.StatusRequest) (*emxv1.StatusReply, error) {
	running, pid, restarts, lastErr := s.sup.XrayState()
	if !running {
		lastErr = s.sup.DownReason(lastErr)
	}
	healthChecked, responsive, healthMessage, healthRestarts, checkedAt := s.sup.XrayHealth()
	var checkedUnix int64
	if !checkedAt.IsZero() {
		checkedUnix = checkedAt.Unix()
	}
	cfgRestarts, liveApplies := s.sup.Counters()
	latest := s.latest()
	return &emxv1.StatusReply{
		DaemonPid: int32(os.Getpid()),
		UptimeSec: int64(time.Since(s.startTime).Seconds()),
		Xray: &emxv1.XrayState{
			Running:         running,
			Pid:             int32(pid),
			Restarts:        restarts,
			LastError:       lastErr,
			HealthChecked:   healthChecked,
			Responsive:      responsive,
			HealthMessage:   healthMessage,
			HealthRestarts:  healthRestarts,
			LastHealthCheck: checkedUnix,
			ConfigRestarts:  int32(cfgRestarts),
			LiveApplies:     int32(liveApplies),
			ParkedNodes:     int32(len(s.sup.ParkedNodes())),
			ConfigError:     s.sup.ConfigError(),
			RejectedNodes:   int32(len(s.sup.RejectedMembers())),
		},
		LatestVersion:   latest,
		UpdateAvailable: latest != "" && selfupdate.Newer(buildVersion, latest),
	}, nil
}

func (s *Server) Shutdown(context.Context, *emxv1.ShutdownRequest) (*emxv1.ShutdownReply, error) {
	s.stopOnce.Do(func() { close(s.stop) })
	return &emxv1.ShutdownReply{}, nil
}
