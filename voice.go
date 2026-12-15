package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sync"
)

const maxClipBytes = 1 << 20 // a 12 s take at 64 kbps is about 100 KB

var clipID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// VoiceStore keeps the recorded clips as <dir>/<id>.mp3, and <dir>/index.json
// mapping each id to a version. The version is the start of a hash of the
// clip, so a new take gets a new version and gets past a home-screen cache.
type VoiceStore struct {
	dir string

	mu    sync.RWMutex
	index map[string]string
}

// OpenVoiceStore opens dir, creating it if needed. If it has no index yet,
// it is seeded with the clips under voice/ in seed (the copy built into the
// binary), so a first install starts with every clip already recorded.
func OpenVoiceStore(dir string, seed fs.FS) (*VoiceStore, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	s := &VoiceStore{dir: dir, index: map[string]string{}}
	b, err := os.ReadFile(s.indexPath())
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &s.index); err != nil {
			return nil, fmt.Errorf("read %s: %w", s.indexPath(), err)
		}
	case errors.Is(err, fs.ErrNotExist):
		if seed != nil {
			if err := s.seed(seed); err != nil {
				return nil, fmt.Errorf("seed clips: %w", err)
			}
		}
	default:
		return nil, err
	}
	return s, nil
}

func (s *VoiceStore) seed(seed fs.FS) error {
	b, err := fs.ReadFile(seed, "voice/index.json")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var index map[string]string
	if err := json.Unmarshal(b, &index); err != nil {
		return err
	}
	for id, version := range index {
		if !clipID.MatchString(id) {
			continue
		}
		data, err := fs.ReadFile(seed, "voice/"+id+".mp3")
		if err != nil {
			continue
		}
		if err := writeAtomic(s.clipPath(id), data); err != nil {
			return err
		}
		s.index[id] = version
	}
	return s.writeIndex(s.index)
}

func (s *VoiceStore) indexPath() string         { return filepath.Join(s.dir, "index.json") }
func (s *VoiceStore) clipPath(id string) string { return filepath.Join(s.dir, id+".mp3") }

// Count is how many clips are recorded.
func (s *VoiceStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.index)
}

// Index returns a copy of the id -> version map.
func (s *VoiceStore) Index() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return maps.Clone(s.index)
}

// IndexJSON is the index as served to the game: sorted, one clip a line.
func (s *VoiceStore) IndexJSON() []byte {
	b, _ := marshalIndex(s.Index())
	return b
}

// ClipPath returns the file for a recorded clip, or false if there is none.
func (s *VoiceStore) ClipPath(id string) (string, bool) {
	if !clipID.MatchString(id) {
		return "", false
	}
	s.mu.RLock()
	_, ok := s.index[id]
	s.mu.RUnlock()
	return s.clipPath(id), ok
}

// Save writes every clip, replacing any earlier take, then the index, and
// returns the new index. Each clip is checked first, so a bad one saves none.
func (s *VoiceStore) Save(clips map[string][]byte) (map[string]string, error) {
	for id, data := range clips {
		if err := checkClip(id, data); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	next := maps.Clone(s.index)
	for id, data := range clips {
		if err := writeAtomic(s.clipPath(id), data); err != nil {
			return nil, err
		}
		next[id] = clipVersion(data)
	}
	if err := s.writeIndex(next); err != nil {
		return nil, err
	}
	s.index = next
	return maps.Clone(next), nil
}

func (s *VoiceStore) writeIndex(index map[string]string) error {
	b, err := marshalIndex(index)
	if err != nil {
		return err
	}
	return writeAtomic(s.indexPath(), b)
}

// ClipError is a clip the store refused; its message can be shown as is.
type ClipError struct{ msg string }

func (e *ClipError) Error() string { return e.msg }

func checkClip(id string, data []byte) error {
	switch {
	case !clipID.MatchString(id):
		return &ClipError{fmt.Sprintf("%q isn't a clip name.", id)}
	case len(data) == 0:
		return &ClipError{fmt.Sprintf("The take for %s is empty.", id)}
	case len(data) > maxClipBytes:
		return &ClipError{fmt.Sprintf("The take for %s is too long.", id)}
	case !looksLikeMP3(data):
		return &ClipError{fmt.Sprintf("The take for %s isn't an mp3.", id)}
	}
	return nil
}

// looksLikeMP3 accepts an ID3 tag or an MPEG audio frame sync at the start.
func looksLikeMP3(b []byte) bool {
	if bytes.HasPrefix(b, []byte("ID3")) {
		return true
	}
	return len(b) >= 2 && b[0] == 0xFF && b[1]&0xE0 == 0xE0
}

func clipVersion(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:10]
}

func marshalIndex(index map[string]string) ([]byte, error) {
	b, err := json.MarshalIndent(index, "", " ") // map keys come out sorted
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// writeAtomic writes to a temporary file and renames it into place, so a
// reader never sees half a file.
func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o640); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
