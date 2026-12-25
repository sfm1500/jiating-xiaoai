package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
)

type song struct {
	Key      string  `json:"key"`
	Token    string  `json:"token"`
	Name     string  `json:"name"`
	Artist   string  `json:"artist"`
	Album    string  `json:"album"`
	Cover    string  `json:"cover"`
	Source   string  `json:"source"`
	Duration float64 `json:"duration"`
	Preview  bool    `json:"preview"`
}

type query struct {
	Keyword string
	Hint    struct {
		Title, Artist string
		Duration      float64
	}
}

func (q *query) valid() bool {
	q.Keyword = strings.TrimSpace(q.Keyword)
	return q.Keyword != "" && len(utf16.Encode([]rune(q.Keyword))) <= 100 && !strings.Contains(q.Keyword, "://")
}

func normalize(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}

// MIoT applies its own acceptance threshold after receiving the best candidate.
func choose(songs []song, q query) *song {
	var best *song
	bestScore := -1
	keyword, title, artist := normalize(q.Keyword), normalize(q.Hint.Title), normalize(q.Hint.Artist)
	for i := range songs {
		s := &songs[i]
		if s.Token == "" || s.Name == "" || s.Preview {
			continue
		}
		name, singer := normalize(s.Name), normalize(s.Artist)
		score := 0
		if name == keyword || name+singer == keyword || singer+name == keyword {
			score += 6
		}
		if title != "" && name == title {
			score += 8
		}
		if artist != "" && strings.Contains(singer, artist) {
			score += 5
		}
		if q.Hint.Duration > 0 && math.Abs(q.Hint.Duration-s.Duration) < 5 {
			score++
		}
		if score > bestScore {
			best, bestScore = s, score
		}
	}
	return best
}

type library struct {
	base, token string
	client      *http.Client
}

// Authentication is specific to a single origin. Even same-host redirects
// are handled explicitly, and media requests never inherit credentials.
func isolatedClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 23 * time.Second
	transport.MaxIdleConns = 8
	transport.IdleConnTimeout = 30 * time.Second
	return &http.Client{Timeout: timeout, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func newLibrary(base, token string) *library { return &library{base, token, isolatedClient(0)} }

func (l *library) request(ctx context.Context, method, path string, body io.Reader, span string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, l.base+path, body)
	if err != nil {
		return nil, errors.New("invalid library request")
	}
	req.Header.Set("Authorization", "Bearer "+l.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if span != "" {
		req.Header.Set("Range", span)
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := l.client.Do(req)
	if err != nil {
		return nil, errors.New("library connection failed")
	}
	return resp, nil
}

func (l *library) songs(ctx context.Context, method, path string, body io.Reader) ([]song, error) {
	resp, err := l.request(ctx, method, path, body, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("library HTTP %d", resp.StatusCode)
	}
	var result struct{ Songs []song }
	if json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&result) != nil {
		return nil, errors.New("invalid library response")
	}
	return result.Songs, nil
}

func (l *library) search(ctx context.Context, keyword string) ([]song, error) {
	return l.songs(ctx, "GET", "/api/search?q="+url.QueryEscape(keyword), nil)
}

func (l *library) alternatives(ctx context.Context, s song) []song {
	ctx, cancel := context.WithTimeout(ctx, 9*time.Second)
	defer cancel()
	data, _ := json.Marshal(map[string]song{"song": s})
	results, _ := l.songs(ctx, "POST", "/api/playback/alternatives", bytes.NewReader(data))
	var tracks []song
	for _, alt := range results {
		if alt.Token != "" && alt.Token != s.Token && !alt.Preview {
			tracks = append(tracks, alt)
		}
		if len(tracks) == 5 {
			break
		}
	}
	return tracks
}

func streamPath(s song) string { return "/api/stream?track=" + url.QueryEscape(s.Token) }

func (l *library) direct(ctx context.Context, s song) string {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	resp, err := l.request(ctx, "GET", streamPath(s)+"&direct=1", nil, "")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != 307 {
		return ""
	}
	u, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return ""
	}
	return u.String()
}
