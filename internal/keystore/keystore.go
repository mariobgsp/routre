package keystore

import (
	"sync"

	"github.com/mariobgsp/routre/internal/config"
)

type Store struct {
	mu   sync.RWMutex
	keys map[string]string
}

func New() *Store { return &Store{keys: map[string]string{}} }

func (s *Store) Get(envName string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.keys[envName]
	return v, ok
}
func (s *Store) Set(envName, value string) { s.mu.Lock(); s.keys[envName] = value; s.mu.Unlock() }

func (s *Store) Refresh(envFilePath, envName string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	nv, present, err := config.EnvFileValue(envFilePath, envName)
	if err != nil || !present {
		return s.keys[envName], false
	}
	if nv == s.keys[envName] {
		return nv, false
	}
	s.keys[envName] = nv
	return nv, true
}
