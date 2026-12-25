package main

import (
	"bufio"
	"context"
	"io"
	"mime"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ticket struct {
	expires      time.Time
	original     song
	mu           sync.Mutex
	alternatives []song
	loaded       bool
	selected     *source
}

type source struct {
	track     song
	directURL string
	checked   time.Time
	firstByte byte
	size      int64
}

func (t *ticket) otherTracks(ctx context.Context, l *library) []song {
	if !t.loaded {
		t.alternatives = l.alternatives(ctx, t.original)
		t.loaded = ctx.Err() == nil
	}
	return t.alternatives
}

func isMP3(resp *http.Response) bool {
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return kind == "audio/mpeg" || kind == "audio/mp3"
}

// Resolve and probe before returning the search result. MIoT allows only
// four seconds for its subsequent one-byte GET, even on slow sources.
func (b *bridge) probe(ctx context.Context, s song, direct bool) *source {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	src := &source{track: s}
	var resp *http.Response
	var err error
	if direct {
		src.directURL = b.library.direct(ctx, s)
		if src.directURL == "" {
			return nil
		}
		req, e := http.NewRequestWithContext(ctx, "GET", src.directURL, nil)
		if e != nil {
			return nil
		}
		req.Header.Set("Range", "bytes=0-0")
		req.Header.Set("Accept-Encoding", "identity")
		resp, err = b.library.client.Do(req)
	} else {
		resp, err = b.library.request(ctx, "GET", streamPath(s), nil, "bytes=0-0")
	}
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 206 {
		return nil
	}
	if direct && !isMP3(resp) {
		return nil
	}
	var first [1]byte
	if _, err := io.ReadFull(resp.Body, first[:]); err != nil {
		return nil
	}
	if isMP3(resp) {
		src.firstByte = first[0]
		if resp.StatusCode == 200 {
			src.size = resp.ContentLength
		} else if total, ok := strings.CutPrefix(resp.Header.Get("Content-Range"), "bytes 0-0/"); ok {
			src.size, _ = strconv.ParseInt(total, 10, 64)
		}
	}
	src.checked = time.Now()
	return src
}

func (b *bridge) resolve(ctx context.Context, t *ticket) *source {
	if b.direct {
		// Reserve time for the proxy if the original and alternative CDNs time out.
		directCtx, stop := context.WithTimeout(ctx, 16*time.Second)
		src := b.findSource(directCtx, t, true)
		stop()
		if src != nil {
			return src
		}
	}
	return b.findSource(ctx, t, false)
}

func (b *bridge) findSource(ctx context.Context, t *ticket, direct bool) *source {
	if src := b.probe(ctx, t.original, direct); src != nil {
		return src
	}
	for _, s := range t.otherTracks(ctx, b.library) {
		if ctx.Err() != nil {
			break
		}
		if src := b.probe(ctx, s, direct); src != nil {
			return src
		}
	}
	return nil
}

func (b *bridge) play(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	b.mu.Lock()
	t := b.tickets[r.PathValue("id")]
	b.mu.Unlock()
	if t == nil || !t.expires.After(time.Now()) {
		http.NotFound(w, r)
		return
	}
	select {
	case b.streamSlots <- struct{}{}:
		defer func() { <-b.streamSlots }()
	default:
		http.Error(w, "busy", 503)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Hour)
	defer cancel()
	t.mu.Lock()
	if t.selected == nil || (t.selected.directURL != "" && time.Since(t.selected.checked) > time.Minute) {
		refresh, stop := context.WithTimeout(ctx, 25*time.Second)
		t.selected = b.resolve(refresh, t)
		stop()
	}
	src := t.selected
	t.mu.Unlock()
	if src == nil {
		http.Error(w, "source unavailable", 502)
		return
	}
	if r.Header.Get("Range") == "bytes=0-0" && src.size > 0 && time.Since(src.checked) < time.Minute {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", "1")
		w.Header().Set("Content-Range", "bytes 0-0/"+strconv.FormatInt(src.size, 10))
		w.WriteHeader(206)
		if r.Method != "HEAD" {
			w.Write([]byte{src.firstByte})
		}
		return
	}
	if src.directURL != "" {
		w.Header().Set("Location", src.directURL)
		w.WriteHeader(307)
		return
	}
	if b.relay(ctx, w, r, src.track, nil) {
		return
	}
	// Once audio has started, switching tracks would invalidate byte offsets.
	if ctx.Err() == nil && (r.Header.Get("Range") == "" || strings.HasPrefix(r.Header.Get("Range"), "bytes=0-")) {
		t.mu.Lock()
		others := t.otherTracks(ctx, b.library)
		t.mu.Unlock()
		for _, s := range append([]song{t.original}, others...) {
			if ctx.Err() != nil {
				break
			}
			if s.Token == src.track.Token {
				continue
			}
			remember := func() {
				t.mu.Lock()
				defer t.mu.Unlock()
				if t.selected == src {
					t.selected = &source{track: s, checked: time.Now()}
				}
			}
			if b.relay(ctx, w, r, s, remember) {
				return
			}
		}
	}
	http.Error(w, "source unavailable", 502)
}

func (b *bridge) relay(ctx context.Context, w http.ResponseWriter, r *http.Request, s song, remember func()) bool {
	span := r.Header.Get("Range")
	resp, err := b.library.request(ctx, r.Method, streamPath(s), nil, span)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case 200, 206:
		if !isMP3(resp) {
			if r.Method == "HEAD" {
				w.Header().Set("Content-Type", "audio/mpeg")
				w.Header().Set("Accept-Ranges", "none")
				return true
			}
			if resp.StatusCode == 206 {
				resp.Body.Close()
				resp, err = b.library.request(ctx, "GET", streamPath(s), nil, "")
				if err != nil {
					return false
				}
				defer resp.Body.Close()
				if resp.StatusCode != 200 {
					return false
				}
			}
			return b.transcode(ctx, w, resp.Body, remember)
		}
	case 416:
		w.Header().Set("Content-Range", resp.Header.Get("Content-Range"))
		w.WriteHeader(416)
		return true
	default:
		return false
	}
	if remember != nil {
		remember()
	}
	for _, key := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges"} {
		if v := resp.Header.Get(key); v != "" {
			w.Header().Set(key, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method != "HEAD" {
		io.Copy(w, resp.Body)
	}
	return true
}

func (b *bridge) transcode(parent context.Context, w http.ResponseWriter, body io.ReadCloser, remember func()) bool {
	select {
	case b.encoders <- struct{}{}:
		defer func() { <-b.encoders }()
	default:
		http.Error(w, "encoder busy", 503)
		return true
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-loglevel", "error", "-protocol_whitelist", "pipe", "-threads", "1", "-i", "pipe:0", "-vn", "-map", "0:a:0", "-threads", "1", "-c:a", "libmp3lame", "-b:a", "192k", "-f", "mp3", "pipe:1")
	cmd.Stdin = body
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return false
	}
	defer func() { cancel(); body.Close(); cmd.Wait() }()
	reader := bufio.NewReader(out)
	if _, err = reader.Peek(512); err != nil {
		return false
	}
	if remember != nil {
		remember()
	}
	w.Header().Set("Content-Type", "audio/mpeg")
	w.Header().Set("Accept-Ranges", "none")
	w.WriteHeader(200)
	io.Copy(w, reader)
	return true
}
