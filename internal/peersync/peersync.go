// Package peersync shares account exhaustion knowledge ("account X cannot serve Y until T") between
// switcher instances on different machines that use the same Google accounts, so one machine never
// wastes requests on an account another machine already found exhausted.
//
// The proxy itself stays bound to localhost; peers talk over a separate, token-authenticated listener
// (intended for a private network such as a Tailscale tailnet).
package peersync

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Mark is one shared exhaustion fact. Accounts are identified by e-mail (IDs may differ per machine).
// Key is "cat:<family>", "verify" or "model:<full model ID>" (not a local fallback-rule key, so instances
// with different rules agree). Since is when the fact was first learned; receivers use it to drop stale
// copies of blocks they have already shortened. Older peers omit it.
type Mark struct {
	Email string    `json:"email"`
	Key   string    `json:"key"`
	Until time.Time `json:"until"`
	Since time.Time `json:"since,omitempty"`
}

// Store is implemented by the failover engine.
type Store interface {
	ExportMarks(ctx context.Context) []Mark
	ImportMarks(ctx context.Context, marks []Mark) int
}

// Config configures a Syncer.
type Config struct {
	Listen       string        // host:port to accept peer pushes/pulls on (e.g. the Tailscale IP)
	Token        string        // shared secret; required
	Peers        []string      // base URLs of other instances, e.g. http://192.0.2.20:1839
	PullInterval time.Duration // periodic catch-up pull (default 30s)
	Logf         func(format string, args ...any)
}

// Syncer pushes local marks to peers immediately and periodically pulls theirs.
type Syncer struct {
	cfg    Config
	store  Store
	client *http.Client
	queue  chan Mark
	srv    *http.Server
	cancel context.CancelFunc
	wg     sync.WaitGroup

	failMu sync.Mutex
	fails  map[string]*peerFailure // key: op+" "+peer
}

// peerFailure tracks a run of consecutive failures so an unreachable peer is logged once, then
// periodically, instead of on every pull tick.
type peerFailure struct {
	count     int
	lastLogAt time.Time
}

// failureLogEvery is how often a peer that keeps failing is reported again.
const failureLogEvery = 10 * time.Minute

func (s *Syncer) noteFailure(op, peer string, err error) {
	key := op + " " + peer
	s.failMu.Lock()
	if s.fails == nil {
		s.fails = make(map[string]*peerFailure)
	}
	f := s.fails[key]
	if f == nil {
		f = &peerFailure{}
		s.fails[key] = f
	}
	f.count++
	now := time.Now()
	logIt := f.count == 1 || now.Sub(f.lastLogAt) >= failureLogEvery
	if logIt {
		f.lastLogAt = now
	}
	count := f.count
	s.failMu.Unlock()
	if !logIt {
		return
	}
	if count == 1 {
		s.cfg.Logf("peersync: %s %s failed: %v", op, peer, err)
	} else {
		s.cfg.Logf("peersync: %s %s still failing (%d times): %v", op, peer, count, err)
	}
}

func (s *Syncer) noteSuccess(op, peer string) {
	key := op + " " + peer
	s.failMu.Lock()
	f := s.fails[key]
	delete(s.fails, key)
	s.failMu.Unlock()
	if f != nil {
		s.cfg.Logf("peersync: %s %s working again after %d failures", op, peer, f.count)
	}
}

const maxBody = 1 << 20

// New validates cfg and returns a Syncer (not yet started).
func New(cfg Config, store Store) (*Syncer, error) {
	if store == nil {
		return nil, errors.New("peersync: store is required")
	}
	if strings.TrimSpace(cfg.Token) == "" || len(cfg.Token) < 16 {
		return nil, errors.New("peersync: a token of at least 16 characters is required")
	}
	if cfg.PullInterval <= 0 {
		cfg.PullInterval = 30 * time.Second
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	peers := make([]string, 0, len(cfg.Peers))
	for _, p := range cfg.Peers {
		if p = strings.TrimRight(strings.TrimSpace(p), "/"); p != "" {
			peers = append(peers, p)
		}
	}
	cfg.Peers = peers
	return &Syncer{
		cfg:    cfg,
		store:  store,
		client: &http.Client{Timeout: 4 * time.Second},
		queue:  make(chan Mark, 512),
	}, nil
}

// Publish queues a locally learned mark for delivery to all peers. Never blocks.
func (s *Syncer) Publish(m Mark) {
	if s == nil || len(s.cfg.Peers) == 0 {
		return
	}
	select {
	case s.queue <- m:
	default: // queue full: the periodic pull will reconcile
	}
}

// Start launches the peer listener (if Listen is set), the push worker and the pull loop.
func (s *Syncer) Start(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	s.cancel = cancel
	if s.cfg.Listen != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/marks", s.handleMarks)
		s.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		serve := func(ln net.Listener) {
			if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.cfg.Logf("peersync: listener stopped: %v", err)
			}
		}
		ln, err := net.Listen("tcp", s.cfg.Listen)
		s.wg.Add(1)
		if err == nil {
			go func() { defer s.wg.Done(); serve(ln) }()
		} else {
			// The private-network address may not exist yet (e.g. Tailscale still starting at boot): keep retrying.
			s.cfg.Logf("peersync: listen %s failed (%v); retrying in the background", s.cfg.Listen, err)
			go func() {
				defer s.wg.Done()
				t := time.NewTicker(10 * time.Second)
				defer t.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-t.C:
						if ln, err := net.Listen("tcp", s.cfg.Listen); err == nil {
							s.cfg.Logf("peersync: now listening on %s", s.cfg.Listen)
							serve(ln)
							return
						}
					}
				}
			}()
		}
	}
	s.wg.Add(2)
	go s.pushLoop(ctx)
	go s.pullLoop(ctx)
	return nil
}

// Stop cancels the workers, shuts the listener down and waits for everything to finish.
func (s *Syncer) Stop(ctx context.Context) {
	if s.cancel != nil {
		s.cancel()
	}
	if s.srv != nil {
		_ = s.srv.Shutdown(ctx)
	}
	s.wg.Wait()
}

func (s *Syncer) authorized(r *http.Request) bool {
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.Token)) == 1
}

func (s *Syncer) handleMarks(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.store.ExportMarks(r.Context()))
	case http.MethodPost:
		var marks []Mark
		if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&marks); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		n := s.store.ImportMarks(r.Context(), marks)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]int{"imported": n})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Syncer) pushLoop(ctx context.Context) {
	defer s.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case m := <-s.queue:
			batch := []Mark{m}
			// Coalesce marks produced by the same failover burst.
			timer := time.NewTimer(150 * time.Millisecond)
		collect:
			for {
				select {
				case m2 := <-s.queue:
					batch = append(batch, m2)
				case <-timer.C:
					break collect
				case <-ctx.Done():
					timer.Stop()
					return
				}
			}
			for _, p := range s.cfg.Peers {
				if err := s.push(ctx, p, batch); err != nil {
					if ctx.Err() == nil {
						s.noteFailure("push to", p, err)
					}
				} else {
					s.noteSuccess("push to", p)
				}
			}
		}
	}
}

func (s *Syncer) push(ctx context.Context, peer string, marks []Mark) error {
	body, _ := json.Marshal(marks)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, peer+"/v1/marks", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// PullOnce fetches every peer's current marks and imports them; returns how many were applied.
func (s *Syncer) PullOnce(ctx context.Context) int {
	total := 0
	for _, p := range s.cfg.Peers {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, p+"/v1/marks", nil)
		if err != nil {
			continue
		}
		req.Header.Set("Authorization", "Bearer "+s.cfg.Token)
		resp, err := s.client.Do(req)
		if err != nil {
			if ctx.Err() == nil {
				s.noteFailure("pull from", p, err)
			}
			continue
		}
		var marks []Mark
		if resp.StatusCode != http.StatusOK {
			s.noteFailure("pull from", p, fmt.Errorf("status %d", resp.StatusCode))
			resp.Body.Close()
			continue
		}
		// One byte over the limit tells a cut-off snapshot from a complete one.
		err = json.NewDecoder(io.LimitReader(resp.Body, maxBody+1)).Decode(&marks)
		resp.Body.Close()
		if err != nil {
			s.noteFailure("pull from", p, fmt.Errorf("bad snapshot: %w", err))
			continue
		}
		s.noteSuccess("pull from", p)
		total += s.store.ImportMarks(ctx, marks)
	}
	return total
}

func (s *Syncer) pullLoop(ctx context.Context) {
	defer s.wg.Done()
	if len(s.cfg.Peers) == 0 {
		return
	}
	s.PullOnce(ctx)
	t := time.NewTicker(s.cfg.PullInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.PullOnce(ctx)
		}
	}
}
