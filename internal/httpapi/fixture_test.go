package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ch "github.com/a840817a/sluice/internal/channel"
	"github.com/a840817a/sluice/internal/config"
	"github.com/a840817a/sluice/internal/export"
	"github.com/a840817a/sluice/internal/index"
)

// fixture is a gateway composed by NewGateway, driven through its router.
//
// This file is the only one in the package's tests that may sleep, poll or
// set a deadline: every wait goes through waitFor or stays, so the timeout
// and the poll interval are defined once.
type fixture struct {
	t       *testing.T
	DataDir string
	cfg     config.Config
	mgr     *ch.Manager
	store   *ch.Store
	router  http.Handler
	cancel  func()
	opts    []fixtureOption
	vod     vodSignals
}

// fixtureSetup is what the options of one boot edit.
type fixtureSetup struct {
	cfg    config.Config
	stored []storedChannel
}

type storedChannel struct {
	id  string
	cfg ch.Config
}

type fixtureOption func(*fixtureSetup)

// withDataDir roots the gateway at dir instead of a fresh temporary
// directory.
func withDataDir(dir string) fixtureOption {
	return func(s *fixtureSetup) { s.cfg.Store.DataDir = dir }
}

// withConfig edits the gateway config after the defaults are set.
func withConfig(edit func(*config.Config)) fixtureOption {
	return func(s *fixtureSetup) { edit(&s.cfg) }
}

// withStoredChannel writes channel id to channels.json before the gateway
// starts, so the gateway restores it. A reboot does not write it again.
func withStoredChannel(id string, cfg ch.Config) fixtureOption {
	return func(s *fixtureSetup) { s.stored = append(s.stored, storedChannel{id, cfg}) }
}

// newFixture starts a gateway over a fresh data directory and stops it when
// the test ends.
func newFixture(t *testing.T, opts ...fixtureOption) *fixture {
	t.Helper()
	return bootFixture(t, opts, true)
}

func bootFixture(t *testing.T, opts []fixtureOption, seed bool) *fixture {
	t.Helper()
	s := fixtureSetup{cfg: config.Config{
		Server: config.ServerConfig{BaseURL: "http://gw.test"},
		Store:  config.StoreConfig{DataDir: t.TempDir()},
		Admin:  config.AdminConfig{Username: testAdminUser, Password: testAdminPass},
		Worker: config.WorkerConfig{FetchWorkers: 4, MaxRetriesStatic: 2},
		Window: config.WindowConfig{Depth: time.Hour},
	}}
	for _, o := range opts {
		o(&s)
	}
	dataDir := s.cfg.Store.DataDir
	if seed && len(s.stored) > 0 {
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			t.Fatal(err)
		}
		st, err := ch.NewStore(filepath.Join(dataDir, "channels.json"))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range s.stored {
			if err := st.Put(c.id, c.cfg); err != nil {
				t.Fatalf("store channel %s: %v", c.id, err)
			}
		}
	}

	f := &fixture{t: t, DataDir: dataDir, cfg: s.cfg, opts: opts}
	ctx, cancel := context.WithCancel(context.Background())
	gw, err := NewGateway(ctx, s.cfg, GatewayOptions{OnVODReady: f.vod.signal})
	if err != nil {
		cancel()
		t.Fatalf("NewGateway: %v", err)
	}
	f.mgr, f.store, f.router, f.cancel = gw.Manager, gw.Store, gw.Handler, cancel
	t.Cleanup(func() {
		f.mgr.StopAll()
		f.cancel()
	})
	return f
}

// reboot stops the gateway and starts a new one over the same data directory
// with the same options, except that stored channels are not written again:
// the new gateway restores what the old one left in channels.json.
func (f *fixture) reboot() *fixture {
	f.t.Helper()
	f.mgr.StopAll()
	f.cancel()
	return bootFixture(f.t, append(slices.Clip(f.opts), withDataDir(f.DataDir)), false)
}

// do serves req through the router.
func (f *fixture) do(req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	return w
}

// admin sends an admin API request with basic auth. A body that is an
// io.Reader is sent as it is; any other non-nil body is sent as JSON.
func (f *fixture) admin(method, path string, body any) *httptest.ResponseRecorder {
	f.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case io.Reader:
		rd = b
	default:
		buf, err := json.Marshal(b)
		if err != nil {
			f.t.Fatalf("encode %s %s body: %v", method, path, err)
		}
		rd = bytes.NewReader(buf)
	}
	req := httptest.NewRequest(method, path, rd)
	req.SetBasicAuth(testAdminUser, testAdminPass)
	return f.do(req)
}

// get requests path without credentials.
func (f *fixture) get(path string) (int, []byte) {
	w := f.do(httptest.NewRequest(http.MethodGet, path, nil))
	return w.Code, w.Body.Bytes()
}

// createChannel creates channel id through the admin API.
func (f *fixture) createChannel(id string, cfg ch.Config) {
	f.t.Helper()
	w := f.admin(http.MethodPost, "/admin/api/channels", struct {
		ID string `json:"id"`
		ch.Config
	}{id, cfg})
	if w.Code != http.StatusCreated {
		f.t.Fatalf("create channel %s: %d %s", id, w.Code, w.Body)
	}
}

// status reads channel id's admin status.
func (f *fixture) status(id string) ch.ChannelStatus {
	f.t.Helper()
	w := f.admin(http.MethodGet, "/admin/api/channels/"+id+"/status", nil)
	if w.Code != http.StatusOK {
		f.t.Fatalf("status of %s: %d %s", id, w.Code, w.Body)
	}
	return decode[ch.ChannelStatus](f.t, w)
}

const (
	waitTimeout = 20 * time.Second
	waitPoll    = 20 * time.Millisecond
)

// waitFor polls cond until it holds, and fails the test after waitTimeout.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(waitPoll)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// stays fails the test unless cond holds throughout d.
func stays(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(waitPoll) {
		if !cond() {
			t.Fatalf("%s stopped holding", what)
		}
	}
}

// waitStatus polls channel id's status until pred holds, and returns it.
func (f *fixture) waitStatus(id, what string, pred func(ch.ChannelStatus) bool) ch.ChannelStatus {
	f.t.Helper()
	var st ch.ChannelStatus
	waitFor(f.t, what, func() bool {
		st = f.status(id)
		return pred(st)
	})
	return st
}

// waitMode waits for channel id to be in mode.
func (f *fixture) waitMode(id, mode string) {
	f.t.Helper()
	f.waitStatus(id, fmt.Sprintf("channel %s to be %s", id, mode), func(st ch.ChannelStatus) bool {
		return st.Mode == mode
	})
}

// waitServed waits for a GET of path to answer 200, and returns the body.
func (f *fixture) waitServed(path string) []byte {
	f.t.Helper()
	var body []byte
	waitFor(f.t, path+" to be served", func() bool {
		var code int
		code, body = f.get(path)
		return code == http.StatusOK
	})
	return body
}

// waitPlaylist waits for the playlist at path to list at least want
// segments, and returns it.
func (f *fixture) waitPlaylist(path string, want int) string {
	f.t.Helper()
	var pl string
	waitFor(f.t, fmt.Sprintf("%s to list %d segments", path, want), func() bool {
		code, body := f.get(path)
		pl = string(body)
		return code == http.StatusOK && strings.Count(pl, "#EXTINF") >= want
	})
	return pl
}

// waitExport waits for Export exportID to end, and returns it.
func (f *fixture) waitExport(exportID string) export.Job {
	f.t.Helper()
	var j export.Job
	waitFor(f.t, "export "+exportID+" to end", func() bool {
		w := f.admin(http.MethodGet, "/admin/api/exports/"+exportID, nil)
		if w.Code != http.StatusOK {
			f.t.Fatalf("GET export %s: %d %s", exportID, w.Code, w.Body)
		}
		j = decode[export.Job](f.t, w)
		return !j.Active()
	})
	return j
}

// waitVODReady waits for channel id's next OnVODReady: each call returns
// once the channel has signalled one more time than when the previous call
// returned.
func (f *fixture) waitVODReady(id string) {
	f.t.Helper()
	f.vod.wait(f.t, id)
}

// vodSignals counts the OnVODReady calls of each channel. Each signal closes
// the current changed channel and replaces it, which wakes every waiter.
type vodSignals struct {
	mu      sync.Mutex
	count   map[string]int
	waited  map[string]int
	changed chan struct{}
}

func (v *vodSignals) signal(channelID string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.init()
	v.count[channelID]++
	close(v.changed)
	v.changed = make(chan struct{})
}

func (v *vodSignals) wait(t *testing.T, channelID string) {
	t.Helper()
	timeout := time.After(waitTimeout)
	for {
		v.mu.Lock()
		v.init()
		want := v.waited[channelID] + 1
		if v.count[channelID] >= want {
			v.waited[channelID] = want
			v.mu.Unlock()
			return
		}
		changed := v.changed
		v.mu.Unlock()
		select {
		case <-changed:
		case <-timeout:
			t.Fatalf("timed out waiting for channel %s to signal VOD ready", channelID)
		}
	}
}

// init makes the zero vodSignals usable; v.mu is held.
func (v *vodSignals) init() {
	if v.changed == nil {
		v.count = make(map[string]int)
		v.waited = make(map[string]int)
		v.changed = make(chan struct{})
	}
}

// decode reads w's body as JSON into a T.
func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, w.Body.String())
	}
	return v
}

// servingIndex returns the index running channel id serves from, for a test
// that builds an index state ingest cannot reach on demand, such as a segment
// committed but held back by the A/V barrier. Like runningConfig, it is one of
// the fixture's few reaches into a running channel past the HTTP interface,
// kept here so that test bodies make none.
func (f *fixture) servingIndex(id string) *index.ChannelIndex {
	f.t.Helper()
	h := f.mgr.Get(id)
	if h == nil {
		f.t.Fatalf("channel %s is not running", id)
	}
	return h.Serving().Index
}

// releaseFIFO opens and closes the writing end of the FIFO at path, over and
// over, until the returned stop is called; stop waits for the last close. A
// read blocked on a FIFO ends only when a writer opens and then closes it, and
// once is not enough: the reader may open the pipe after the writer closed it
// and wait in open, and on macOS a reader whose open overlaps the close can
// wait in read. O_RDWR does not itself wait for a reader.
func releaseFIFO(t *testing.T, path string) (stop func()) {
	t.Helper()
	done := make(chan struct{})
	released := make(chan struct{})
	go func() {
		defer close(released)
		for {
			pw, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Error(err)
				return
			}
			pw.Close()
			select {
			case <-done:
				return
			case <-time.After(waitPoll):
			}
		}
	}()
	stop = sync.OnceFunc(func() { close(done); <-released })
	t.Cleanup(stop)
	return stop
}

// runningConfig returns the config channel id's runtime holds in memory. It is
// the one read of a running channel's in-memory config, which the status JSON
// does not expose.
func (f *fixture) runningConfig(id string) ch.Config {
	f.t.Helper()
	rt := f.mgr.Get(id)
	if rt == nil {
		f.t.Fatalf("channel %s is not running", id)
	}
	return rt.Config()
}
