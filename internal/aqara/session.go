package aqara

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// Session represents persisted Aqara cloud credentials and device headers.
type Session struct {
	PhoneID     string            `json:"phone_id,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Country     string            `json:"country,omitempty"`
	Area        string            `json:"area,omitempty"`
	Host        string            `json:"host,omitempty"`
	AppID       string            `json:"appid,omitempty"`
	AppKey      string            `json:"appkey,omitempty"`
	UserID      string            `json:"user_id,omitempty"`
	Token       string            `json:"token,omitempty"`
	Account     string            `json:"account,omitempty"`
	CreatedAt   float64           `json:"created_at,omitempty"`
	RefreshedAt float64           `json:"refreshed_at,omitempty"`
}

func (s *Session) Valid() bool {
	return s != nil && s.Token != "" && s.UserID != ""
}

func (s *Session) Clone() *Session {
	if s == nil {
		return nil
	}
	cp := *s
	if s.Headers != nil {
		cp.Headers = make(map[string]string, len(s.Headers))
		for k, v := range s.Headers {
			cp.Headers[k] = v
		}
	}
	return &cp
}

// SessionStore atomically persists a Session to disk with mode 0600.
type SessionStore struct {
	mu   sync.Mutex
	path string
}

func NewSessionStore(path string) *SessionStore { return &SessionStore{path: path} }

func (st *SessionStore) Path() string { return st.path }

func (st *SessionStore) Load() (*Session, error) {
	st.mu.Lock()
	defer st.mu.Unlock()

	data, err := os.ReadFile(st.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var s Session
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func (st *SessionStore) Save(s *Session) error {
	st.mu.Lock()
	defer st.mu.Unlock()

	dir := filepath.Dir(st.path)
	if dir == "" {
		dir = "."
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".session-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpName, st.path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
