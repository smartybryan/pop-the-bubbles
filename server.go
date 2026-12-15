package main

import (
	"embed"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
)

// The game is a static site: the same files GitHub Pages or a double-click
// would open. voice/ is built in only to seed a first install; after that the
// clips are served from the data directory.
//
//go:embed index.html record.html manifest.json *.js *.css *.png *.svg vendor voice
var site embed.FS

const (
	maxUploadBytes  = 64 << 20
	maxClipsPerSend = 500
)

const contentSecurityPolicy = "default-src 'self'; img-src 'self' data: blob:; media-src 'self' blob:; " +
	"style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'; " +
	"frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

type Server struct {
	voices *VoiceStore
	auth   *Auth
	static http.Handler
}

func NewServer(voices *VoiceStore, auth *Auth) *Server {
	return &Server{voices: voices, auth: auth, static: http.FileServerFS(site)}
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handleStatic)
	mux.HandleFunc("GET /voice/index.json", s.handleVoiceIndex)
	mux.HandleFunc("GET /voice/{file}", s.handleClip)
	mux.HandleFunc("GET /api/me", s.handleMe)
	mux.HandleFunc("POST /api/login", s.mutating(s.handleLogin))
	mux.HandleFunc("POST /api/logout", s.mutating(s.handleLogout))
	mux.HandleFunc("POST /api/voice", s.mutating(s.signedIn(s.handleSaveClips)))
	return headers(mux)
}

func headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		next.ServeHTTP(w, r)
	})
}

// mutating requires a custom header, which a cross-site form cannot send.
// Together with SameSite=Strict cookies this blocks cross-site request forgery.
func (s *Server) mutating(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Pop") != "1" {
			writeError(w, http.StatusForbidden, "Missing request header.")
			return
		}
		h(w, r)
	}
}

func (s *Server) signedIn(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.auth.SignedIn(r) {
			writeError(w, http.StatusUnauthorized, "Sign in to save recordings.")
			return
		}
		h(w, r)
	}
}

// handleStatic serves the game's own files. Pages are always revalidated;
// scripts and styles carry a ?v= stamp that changes with every release, so a
// stamped request can be cached for good.
func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	// no folder listings, and the built-in clips only seed the data directory
	if (r.URL.Path != "/" && strings.HasSuffix(r.URL.Path, "/")) || strings.HasPrefix(r.URL.Path, "/voice/") {
		http.NotFound(w, r)
		return
	}
	switch {
	case r.URL.Path == "/" || strings.HasSuffix(r.URL.Path, ".html"):
		w.Header().Set("Cache-Control", "no-cache")
	case r.URL.Query().Has("v"):
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	default:
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	s.static.ServeHTTP(w, r)
}

func (s *Server) handleVoiceIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(s.voices.IndexJSON())
}

// handleClip serves voice/<id>.mp3. The game asks for ?v=<version>, which
// changes with every new take, so those can be cached for good.
func (s *Server) handleClip(w http.ResponseWriter, r *http.Request) {
	id, ok := strings.CutSuffix(r.PathValue("file"), ".mp3")
	if !ok {
		http.NotFound(w, r)
		return
	}
	path, ok := s.voices.ClipPath(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.Error(w, "can't read clip", http.StatusInternalServerError)
		return
	}
	if r.URL.Query().Has("v") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	w.Header().Set("Content-Type", "audio/mpeg")
	http.ServeContent(w, r, "", info.ModTime(), f)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]bool{"signedIn": s.auth.SignedIn(r)})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Couldn't read that.")
		return
	}
	switch err := s.auth.Login(w, r, body.Password); {
	case errors.Is(err, errTooMany):
		writeError(w, http.StatusTooManyRequests, "Too many wrong passwords. Wait 15 minutes and try again.")
	case err != nil:
		writeError(w, http.StatusUnauthorized, "That's not the password.")
	default:
		writeJSON(w, http.StatusOK, map[string]bool{"signedIn": true})
	}
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.auth.Logout(w, r)
	writeJSON(w, http.StatusOK, map[string]bool{"signedIn": false})
}

// handleSaveClips takes a multipart form with one mp3 per clip, each part
// named for its clip id, saves them all, and returns the new index.
func (s *Server) handleSaveClips(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(maxUploadBytes); err != nil {
		writeError(w, http.StatusBadRequest, "Couldn't read the recordings.")
		return
	}
	defer r.MultipartForm.RemoveAll()

	files := r.MultipartForm.File
	if len(files) == 0 {
		writeError(w, http.StatusBadRequest, "There were no recordings in that.")
		return
	}
	if len(files) > maxClipsPerSend {
		writeError(w, http.StatusBadRequest, "That's too many recordings at once.")
		return
	}
	clips := make(map[string][]byte, len(files))
	for id, headers := range files {
		if len(headers) != 1 {
			writeError(w, http.StatusBadRequest, "Each clip can only have one take.")
			return
		}
		data, err := readPart(headers[0])
		if err != nil {
			writeError(w, http.StatusBadRequest, "Couldn't read the recordings.")
			return
		}
		clips[id] = data
	}

	index, err := s.voices.Save(clips)
	var clipErr *ClipError
	switch {
	case errors.As(err, &clipErr):
		writeError(w, http.StatusBadRequest, clipErr.Error())
		return
	case err != nil:
		log.Printf("save clips: %v", err)
		writeError(w, http.StatusInternalServerError, "The server couldn't save the recordings.")
		return
	}
	log.Printf("saved %d clips", len(clips))
	writeJSON(w, http.StatusOK, map[string]any{"saved": len(clips), "index": index})
}

func readPart(h *multipart.FileHeader) ([]byte, error) {
	f, err := h.Open()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxClipBytes+1))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
