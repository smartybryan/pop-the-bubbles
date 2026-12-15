package main

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

const testPassword = "green-kazoo"

// a minimal mp3 frame header followed by padding
var fakeMP3 = append([]byte{0xFF, 0xFB, 0x50, 0xC4}, bytes.Repeat([]byte{0}, 200)...)

func newTestServer(t *testing.T, seed fstest.MapFS) (*httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	voices, err := OpenVoiceStore(filepath.Join(dir, "voice"), seed)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := NewAuth(dir, testPassword, false)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(NewServer(voices, auth).Routes())
	t.Cleanup(ts.Close)
	return ts, dir
}

type client struct {
	t    *testing.T
	base string
	http *http.Client
}

func newClient(t *testing.T, ts *httptest.Server) *client {
	jar, _ := cookiejar.New(nil)
	return &client{t: t, base: ts.URL, http: &http.Client{Jar: jar}}
}

func (c *client) do(method, path string, body io.Reader, contentType string, popHeader bool) (*http.Response, []byte) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		c.t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if popHeader {
		req.Header.Set("X-Pop", "1")
	}
	res, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, b
}

func (c *client) login(password string) int {
	c.t.Helper()
	body, _ := json.Marshal(map[string]string{"password": password})
	res, _ := c.do("POST", "/api/login", bytes.NewReader(body), "application/json", true)
	return res.StatusCode
}

func (c *client) send(clips map[string][]byte) (*http.Response, []byte) {
	c.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for id, data := range clips {
		part, _ := mw.CreateFormFile(id, id+".mp3")
		part.Write(data)
	}
	mw.Close()
	return c.do("POST", "/api/voice", &buf, mw.FormDataContentType(), true)
}

func TestServesTheGame(t *testing.T) {
	ts, _ := newTestServer(t, nil)
	c := newClient(t, ts)

	res, body := c.do("GET", "/", nil, "", false)
	if res.StatusCode != 200 || !strings.Contains(string(body), "app.js") {
		t.Fatalf("GET / = %d, want the game page", res.StatusCode)
	}
	if got := res.Header.Get("Cache-Control"); got != "no-cache" {
		t.Errorf("page Cache-Control = %q, want no-cache", got)
	}
	res, _ = c.do("GET", "/app.js?v=1", nil, "", false)
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Cache-Control"), "immutable") {
		t.Errorf("stamped script = %d %q, want 200 and cached for good", res.StatusCode, res.Header.Get("Cache-Control"))
	}
	for _, path := range []string{"/record.html", "/vendor/lame.min.js", "/manifest.json"} {
		if res, _ := c.do("GET", path, nil, "", false); res.StatusCode != 200 {
			t.Errorf("GET %s = %d, want 200", path, res.StatusCode)
		}
	}
	for _, path := range []string{"/vendor/", "/voice/", "/main.go", "/go.mod"} {
		if res, _ := c.do("GET", path, nil, "", false); res.StatusCode != 404 {
			t.Errorf("GET %s = %d, want 404", path, res.StatusCode)
		}
	}
}

func TestSeedsClipsOnFirstStart(t *testing.T) {
	seed := fstest.MapFS{
		"voice/index.json":    {Data: []byte(`{"cheer-yay":"abc123"}`)},
		"voice/cheer-yay.mp3": {Data: fakeMP3},
	}
	ts, dir := newTestServer(t, seed)
	c := newClient(t, ts)

	_, body := c.do("GET", "/voice/index.json", nil, "", false)
	var index map[string]string
	json.Unmarshal(body, &index)
	if index["cheer-yay"] != "abc123" {
		t.Fatalf("index = %s, want the seeded clip", body)
	}
	res, clip := c.do("GET", "/voice/cheer-yay.mp3?v=abc123", nil, "", false)
	if res.StatusCode != 200 || !bytes.Equal(clip, fakeMP3) || res.Header.Get("Content-Type") != "audio/mpeg" {
		t.Fatalf("clip = %d %q, want the seeded mp3", res.StatusCode, res.Header.Get("Content-Type"))
	}

	// a second start keeps what's on disk and doesn't reseed
	os.WriteFile(filepath.Join(dir, "voice", "index.json"), []byte(`{}`), 0o640)
	voices, err := OpenVoiceStore(filepath.Join(dir, "voice"), seed)
	if err != nil || voices.Count() != 0 {
		t.Fatalf("reopen: %d clips, %v; want 0 (not reseeded)", voices.Count(), err)
	}
}

func TestSavingNeedsSignIn(t *testing.T) {
	ts, _ := newTestServer(t, nil)
	c := newClient(t, ts)

	if res, _ := c.send(map[string][]byte{"cheer-yay": fakeMP3}); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("send signed out = %d, want 401", res.StatusCode)
	}
	if code := c.login("wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong password = %d, want 401", code)
	}
	if code := c.login(testPassword); code != 200 {
		t.Fatalf("right password = %d, want 200", code)
	}
	_, body := c.do("GET", "/api/me", nil, "", false)
	if !strings.Contains(string(body), `"signedIn":true`) {
		t.Fatalf("/api/me = %s, want signed in", body)
	}

	c.do("POST", "/api/logout", nil, "", true)
	if res, _ := c.send(map[string][]byte{"cheer-yay": fakeMP3}); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("send after sign-out = %d, want 401", res.StatusCode)
	}
}

func TestMutatingRequestsNeedHeader(t *testing.T) {
	ts, _ := newTestServer(t, nil)
	c := newClient(t, ts)
	body, _ := json.Marshal(map[string]string{"password": testPassword})
	if res, _ := c.do("POST", "/api/login", bytes.NewReader(body), "application/json", false); res.StatusCode != http.StatusForbidden {
		t.Fatalf("login without X-Pop = %d, want 403", res.StatusCode)
	}
}

func TestSaveClips(t *testing.T) {
	ts, dir := newTestServer(t, nil)
	c := newClient(t, ts)
	c.login(testPassword)

	res, body := c.send(map[string][]byte{"cheer-yay": fakeMP3, "count-3": fakeMP3})
	if res.StatusCode != 200 {
		t.Fatalf("send = %d %s", res.StatusCode, body)
	}
	var got struct {
		Saved int               `json:"saved"`
		Index map[string]string `json:"index"`
	}
	json.Unmarshal(body, &got)
	if got.Saved != 2 || len(got.Index["cheer-yay"]) != 10 {
		t.Fatalf("response = %s, want 2 saved with 10-character versions", body)
	}
	first := got.Index["cheer-yay"]

	// the game sees it straight away
	if res, clip := c.do("GET", "/voice/cheer-yay.mp3?v="+first, nil, "", false); res.StatusCode != 200 || !bytes.Equal(clip, fakeMP3) {
		t.Fatalf("new clip = %d, want it served", res.StatusCode)
	}

	// a new take gets a new version; the other clip keeps its own
	take2 := append(bytes.Clone(fakeMP3), 1)
	_, body = c.send(map[string][]byte{"cheer-yay": take2})
	json.Unmarshal(body, &got)
	if got.Index["cheer-yay"] == first || got.Index["count-3"] == "" {
		t.Fatalf("after retake index = %v, want a new version and count-3 kept", got.Index)
	}
	onDisk, _ := os.ReadFile(filepath.Join(dir, "voice", "index.json"))
	if !strings.Contains(string(onDisk), got.Index["cheer-yay"]) {
		t.Fatalf("index.json on disk = %s, want the new version", onDisk)
	}
}

func TestSaveRejectsBadClips(t *testing.T) {
	ts, _ := newTestServer(t, nil)
	c := newClient(t, ts)
	c.login(testPassword)

	cases := map[string]map[string][]byte{
		"not an mp3":     {"cheer-yay": []byte("<html>")},
		"bad name":       {"../secret": fakeMP3},
		"upper case":     {"Cheer": fakeMP3},
		"too big":        {"cheer-yay": append(bytes.Clone(fakeMP3), make([]byte, maxClipBytes)...)},
		"one bad of two": {"cheer-yay": fakeMP3, "count-3": []byte("nope")},
	}
	for name, clips := range cases {
		t.Run(name, func(t *testing.T) {
			if res, body := c.send(clips); res.StatusCode != http.StatusBadRequest {
				t.Fatalf("send = %d %s, want 400", res.StatusCode, body)
			}
		})
	}
	_, body := c.do("GET", "/voice/index.json", nil, "", false)
	if strings.TrimSpace(string(body)) != "{}" {
		t.Fatalf("index after bad sends = %s, want nothing saved", body)
	}
}

func TestLoginRateLimit(t *testing.T) {
	ts, _ := newTestServer(t, nil)
	c := newClient(t, ts)
	for range loginMaxFailures {
		c.login("wrong")
	}
	if code := c.login(testPassword); code != http.StatusTooManyRequests {
		t.Fatalf("after %d wrong tries = %d, want 429", loginMaxFailures, code)
	}
}

func TestClipNotFound(t *testing.T) {
	ts, _ := newTestServer(t, nil)
	c := newClient(t, ts)
	for _, path := range []string{"/voice/nope.mp3", "/voice/index.txt", "/voice/..%2fsecret.key"} {
		if res, _ := c.do("GET", path, nil, "", false); res.StatusCode != 404 {
			t.Errorf("GET %s = %d, want 404", path, res.StatusCode)
		}
	}
}
