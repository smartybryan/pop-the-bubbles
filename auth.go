package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie = "pop_session"
	sessionMaxAge = 365 * 24 * time.Hour

	loginWindow      = 15 * time.Minute
	loginMaxFailures = 10
)

// Auth checks the recording password and issues signed session cookies, so a
// device signs in once and the password isn't kept in the page.
type Auth struct {
	passHash   [32]byte
	key        []byte
	trustProxy bool
	now        func() time.Time

	mu       sync.Mutex
	failures map[string][]time.Time
}

// NewAuth loads or creates the signing secret in dataDir. The cookie key is
// derived from the secret and the password, so changing the password signs
// every device out.
func NewAuth(dataDir, password string, trustProxy bool) (*Auth, error) {
	secret, err := loadSecret(filepath.Join(dataDir, "secret.key"))
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("session:" + password))
	return &Auth{
		passHash:   sha256.Sum256([]byte(password)),
		key:        mac.Sum(nil),
		trustProxy: trustProxy,
		now:        time.Now,
		failures:   map[string][]time.Time{},
	}, nil
}

func loadSecret(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err == nil && len(b) >= 32 {
		return b, nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	secret := make([]byte, 32)
	rand.Read(secret)
	if err := os.WriteFile(path, secret, 0o600); err != nil {
		return nil, err
	}
	return secret, nil
}

// SignedIn reports whether the request carries a valid session cookie.
func (a *Auth) SignedIn(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	expires, sig, ok := strings.Cut(c.Value, ".")
	if !ok {
		return false
	}
	want, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(want, a.sign(expires)) {
		return false
	}
	unix, err := strconv.ParseInt(expires, 10, 64)
	return err == nil && a.now().Unix() < unix
}

func (a *Auth) sign(value string) []byte {
	mac := hmac.New(sha256.New, a.key)
	mac.Write([]byte(value))
	return mac.Sum(nil)
}

// Login checks the password. It returns errTooMany after too many wrong
// tries from one address, and errWrongPassword for a wrong one.
func (a *Auth) Login(w http.ResponseWriter, r *http.Request, password string) error {
	ip := a.clientIP(r)
	if a.tooMany(ip) {
		return errTooMany
	}
	got := sha256.Sum256([]byte(password))
	if subtle.ConstantTimeCompare(got[:], a.passHash[:]) != 1 {
		a.fail(ip)
		return errWrongPassword
	}
	expires := strconv.FormatInt(a.now().Add(sessionMaxAge).Unix(), 10)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    expires + "." + base64.RawURLEncoding.EncodeToString(a.sign(expires)),
		Path:     "/",
		MaxAge:   int(sessionMaxAge / time.Second),
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteStrictMode,
	})
	return nil
}

// Logout clears the session cookie.
func (a *Auth) Logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: isHTTPS(r), SameSite: http.SameSiteStrictMode,
	})
}

var (
	errTooMany       = errors.New("too many wrong passwords")
	errWrongPassword = errors.New("wrong password")
)

func (a *Auth) tooMany(ip string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.recent(ip)) >= loginMaxFailures
}

func (a *Auth) fail(ip string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.failures[ip] = append(a.recent(ip), a.now())
}

// recent drops failures older than the window. Callers hold a.mu.
func (a *Auth) recent(ip string) []time.Time {
	cutoff := a.now().Add(-loginWindow)
	kept := a.failures[ip][:0]
	for _, t := range a.failures[ip] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(a.failures, ip)
		return nil
	}
	a.failures[ip] = kept
	return kept
}

// clientIP is the visitor's address. Behind a proxy that is the last entry
// of X-Forwarded-For, the one the proxy itself added.
func (a *Auth) clientIP(r *http.Request) string {
	if a.trustProxy {
		if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
			parts := strings.Split(fwd, ",")
			return strings.TrimSpace(parts[len(parts)-1])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}
