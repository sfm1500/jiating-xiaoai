package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const searchPath = "/api/search/topone"

func randomID() string {
	var id [24]byte
	rand.Read(id[:])
	return base64.RawURLEncoding.EncodeToString(id[:])
}

func origin(key string, remote bool) string {
	value := strings.TrimRight(os.Getenv(key), "/")
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && (u.Scheme != "http" || remote)) {
		log.Fatal("invalid service origin: ", key)
	}
	return value
}

type bridge struct {
	public, key                        string
	library                            *library
	player                             *songloft
	direct                             bool
	ready                              atomic.Bool
	mu                                 sync.Mutex
	tickets                            map[string]*ticket
	searchSlots, streamSlots, encoders chan struct{}
}

func newBridge(public string, lib *library) *bridge {
	return &bridge{public: public, key: randomID(), library: lib, tickets: make(map[string]*ticket),
		searchSlots: make(chan struct{}, 3), streamSlots: make(chan struct{}, 6), encoders: make(chan struct{}, 1)}
}

func (b *bridge) issue(t *ticket) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	var oldest string
	for key, entry := range b.tickets {
		if !entry.expires.After(now) {
			delete(b.tickets, key)
			continue
		}
		if oldest == "" || entry.expires.Before(b.tickets[oldest].expires) {
			oldest = key
		}
	}
	if len(b.tickets) >= 128 {
		delete(b.tickets, oldest)
	}
	id := randomID() + ".mp3"
	location := b.public + "/play/" + id
	t.expires = now.Add(2 * time.Hour)
	b.tickets[id] = t
	return location
}

func response(w http.ResponseWriter, code int, message string, data any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	status := code
	if code == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"code": code, "msg": message, "data": data})
}

func (b *bridge) search(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+b.key)) != 1 {
		response(w, 401, "invalid bridge credential", nil)
		return
	}
	select {
	case b.searchSlots <- struct{}{}:
		defer func() { <-b.searchSlots }()
	default:
		response(w, 429, "busy", nil)
		return
	}
	var q query
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&q) != nil || !q.valid() {
		response(w, 400, "invalid keyword", nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 32*time.Second)
	defer cancel()
	songs, err := b.library.search(ctx, q.Keyword)
	if err != nil {
		log.Printf("search failed: %v", err)
		response(w, 502, "library unavailable", nil)
		return
	}
	match := choose(songs, q)
	if match == nil {
		response(w, 0, "no match", nil)
		return
	}
	t := &ticket{original: *match}
	t.selected = b.resolve(ctx, t)
	if t.selected == nil {
		response(w, 0, "no playable source", nil)
		return
	}
	response(w, 0, "ok", map[string]any{"title": match.Name, "artist": match.Artist, "duration": match.Duration, "album": match.Album, "cover_url": match.Cover, "url": b.issue(t)})
}

func (b *bridge) routes(internal bool) *http.ServeMux {
	mux := http.NewServeMux()
	if internal {
		mux.HandleFunc("POST "+searchPath, b.search)
	} else {
		mux.HandleFunc("GET /play/{id}", b.play)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if !b.ready.Load() {
			http.Error(w, "starting", 503)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	return mux
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "health" {
		c := http.Client{Timeout: 2 * time.Second}
		resp, err := c.Get("http://127.0.0.1:8090/healthz")
		if err != nil || resp.StatusCode != 200 {
			os.Exit(1)
		}
		resp.Body.Close()
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	lib := newLibrary(origin("JIATING_URL", true), os.Getenv("JIATING_TOKEN"))
	if !regexp.MustCompile(`^jt_[A-Za-z0-9_-]{43}$`).MatchString(lib.token) {
		log.Fatal("set JIATING_TOKEN to the raw device token")
	}
	b := newBridge(origin("PUBLIC_URL", true), lib)
	b.direct = os.Getenv("DIRECT_PLAY") != "false"

	b.player = newSongloft(origin("SONGLOFT_URL", false), os.Getenv("ADMIN_USERNAME"), os.Getenv("ADMIN_PASSWORD"))
	if len(b.player.password) < 12 || b.player.username == "" {
		log.Fatal("configure an administrator and a password of at least 12 characters")
	}
	internal := origin("BRIDGE_URL", false)
	var servers []*http.Server
	for addr, local := range map[string]bool{":8090": false, ":8091": true} {
		srv := &http.Server{Addr: addr, Handler: b.routes(local), ReadTimeout: 10 * time.Second, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 2 * time.Hour, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16384}
		servers = append(servers, srv)
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Fatal(err)
			}
		}()
	}
	for ctx.Err() == nil {
		err := b.configure(ctx, internal)
		if err == nil {
			b.ready.Store(true)
			log.Print("Songloft MIoT configured; bridge ready")
			break
		}
		log.Printf("setup: %v; retrying in 15s", err)
		select {
		case <-time.After(15 * time.Second):
		case <-ctx.Done():
		}
	}
	<-ctx.Done()
	for _, srv := range servers {
		srv.Close()
	}
}
