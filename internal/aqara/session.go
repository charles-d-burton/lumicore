package aqara

import (
	"maps"
	"sync"

	"github.com/charles-d-burton/lumicore/internal/persist"
)

// Session holds persisted Aqara cloud credentials and device headers.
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
	cp.Headers = maps.Clone(s.Headers)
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

	var s Session
	ok, err := persist.ReadJSON(st.path, &s)
	if err != nil || !ok {
		return nil, err
	}
	return &s, nil
}

func (st *SessionStore) Save(s *Session) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	return persist.WriteJSONAtomic(st.path, s)
}
