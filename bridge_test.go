package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func request(h http.Handler, method, target, body, auth, span string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if span != "" {
		req.Header.Set("Range", span)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func searchURL(t *testing.T, b *bridge) string {
	t.Helper()
	resp := request(b.routes(true), "POST", searchPath, `{"keyword":"测试","hint":{"title":"测试","artist":"甲"}}`, "Bearer "+b.key, "")
	var data struct{ Data struct{ URL string } }
	if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &data) != nil || !strings.HasPrefix(data.Data.URL, b.public+"/play/") || strings.Contains(resp.Body.String(), b.library.token) {
		t.Fatalf("bad search response %v", resp.Code)
	}
	return data.Data.URL
}

func TestDirectFallbackAndExpiry(t *testing.T) {
	var hits atomic.Int32
	cdn := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Range") != "bytes=0-0" {
			t.Error("unexpected CDN headers")
		}
		hits.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Content-Range", "bytes 0-0/100")
		w.WriteHeader(206)
		io.WriteString(w, "I")
	}))
	defer cdn.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer library-secret" {
			t.Error("missing device credential")
		}
		switch r.URL.Path {
		case "/api/search":
			io.WriteString(w, `{"songs":[{"name":"测试","artist":"乙","token":"wrong"},{"key":"abc","source":"test","name":"测试","artist":"甲","token":"song1"}]}`)
		case "/api/playback/alternatives":
			var req struct{ Song song }
			json.NewDecoder(r.Body).Decode(&req)
			if req.Song.Key != "abc" || req.Song.Token != "song1" {
				t.Error("incorrect song")
			}
			io.WriteString(w, `{"songs":[{"token":"sample","preview":true},{"token":"song2"}]}`)
		case "/api/stream":
			if r.URL.Query().Get("direct") != "1" {
				t.Error("unexpected proxy")
			}
			switch r.URL.Query().Get("track") {
			case "song1":
				w.WriteHeader(404)
			case "song2":
				w.Header().Set("Location", cdn.URL+"/audio")
				w.WriteHeader(307)
			default:
				t.Error("bad alternative")
				w.WriteHeader(404)
			}
		default:
			t.Error("unexpected API")
		}
	}))
	defer upstream.Close()
	lib := newLibrary(upstream.URL, "library-secret")
	lib.client.Transport = cdn.Client().Transport
	b := newBridge("https://test.invalid", lib)
	b.direct = true
	target := searchURL(t, b)
	public := b.routes(false)
	probe := request(public, "GET", target, "", "", "bytes=0-0")
	if probe.Code != 206 || probe.Body.String() != "I" {
		t.Fatal("invalid probe")
	}
	id := strings.TrimPrefix(target, b.public+"/play/")
	b.tickets[id].selected.checked = time.Now().Add(-2 * time.Minute)
	actual := request(public, "GET", target, "", "", "")
	if actual.Code != 307 || actual.Header().Get("Location") != cdn.URL+"/audio" || hits.Load() != 2 {
		t.Fatal("redirect or refresh failed")
	}
	b.tickets[id].expires = time.Now().Add(-time.Second)
	if request(public, "GET", target, "", "", "").Code != 404 {
		t.Fatal("expired ticket")
	}
}

func TestProxyRangeAndRetry(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/search":
			io.WriteString(w, `{"songs":[{"name":"测试","token":"first"}]}`)
		case "/api/playback/alternatives":
			io.WriteString(w, `{"songs":[{"token":"second"}]}`)
		case "/api/stream":
			if r.URL.Query().Get("direct") != "" {
				t.Error("unexpected direct request")
			}
			if r.URL.Query().Get("track") == "first" && r.Header.Get("Range") == "" && r.Method == "GET" {
				w.WriteHeader(502)
				return
			}
			w.Header().Set("Content-Type", "audio/mpeg")
			http.ServeContent(w, r, "fixture.mp3", time.Time{}, strings.NewReader("ID3TEST"))
		}
	}))
	defer upstream.Close()
	b := newBridge("https://test.invalid", newLibrary(upstream.URL, "secret"))
	target := searchURL(t, b)
	for _, tc := range []struct {
		method, span string
		status       int
		body         string
	}{
		{"GET", "bytes=0-0", 206, "I"}, {"GET", "bytes=2-3", 206, "3T"}, {"GET", "bytes=70-", 416, ""}, {"HEAD", "", 200, ""}, {"GET", "", 200, "ID3TEST"},
	} {
		w := request(b.routes(false), tc.method, target, "", "", tc.span)
		if w.Code != tc.status || w.Body.String() != tc.body {
			t.Errorf("%s %s: status %d body %q", tc.method, tc.span, w.Code, w.Body.String())
		}
	}
}

func TestAccessAndLimits(t *testing.T) {
	b := newBridge("https://test.invalid", newLibrary("https://library.invalid", "secret"))
	if request(b.routes(false), "POST", searchPath, "", "", "").Code != 404 || request(b.routes(true), "POST", searchPath, "", "", "").Code != 401 {
		t.Fatal("search exposed")
	}
	if request(b.routes(true), "POST", searchPath, "{}", "Bearer "+b.key, "").Code != 400 {
		t.Fatal("empty keyword accepted")
	}
	for range 140 {
		b.issue(&ticket{})
	}
	if len(b.tickets) != 128 {
		t.Fatal("ticket cap")
	}
	for range cap(b.streamSlots) {
		b.streamSlots <- struct{}{}
	}
	if request(b.routes(false), "GET", b.issue(&ticket{}), "", "", "").Code != 503 {
		t.Fatal("missing concurrency limit")
	}
}

func TestTranscodeSilence(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("requires ffmpeg")
	}
	silent, err := exec.Command("ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "anullsrc", "-t", "0.3", "-f", "wav", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	b := newBridge("", nil)
	w := httptest.NewRecorder()
	if !b.transcode(context.Background(), w, io.NopCloser(bytes.NewReader(silent)), nil) || w.Body.Len() < 512 || w.Header().Get("Content-Type") != "audio/mpeg" {
		t.Fatal("no MP3 output")
	}
}
