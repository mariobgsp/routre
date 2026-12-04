package keystore

import (
	"github.com/mariobgsp/routre/internal/config"
	"sync"
)

type Store struct {
	mu sync.RWMutex
	m  map[string]string
}

func New() *Store { return &Store{m: map[string]string{}} }
func (s *Store) Get(k string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.m[k]
	return v, ok
}
func (s *Store) Set(k, value string) { s.mu.Lock(); s.m[k] = value; s.mu.Unlock() }
func (s *Store) Refresh(envFilePath, envName string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	nv, present, err := config.EnvFileValue(envFilePath, envName)
	if err != nil || !present {
		return s.m[envName], false
	}
	if nv == s.m[envName] {
		return nv, false
	}
	s.m[envName] = nv
	return nv, true
}
