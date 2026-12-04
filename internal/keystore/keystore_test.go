package keystore

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSetGetAndRefresh(t *testing.T) {
	s := New()
	s.Set("A", "v1")
	if v, ok := s.Get("A"); !ok || v != "v1" {
		t.Fatalf("Get(A) = %q %v", v, ok)
	}
	envPath := filepath.Join(t.TempDir(), "routre.env")
	cases := []struct {
		name, content, value, want string
		changed                    bool
	}{
		{"rotated", "K=new\n", "old", "new", true},
		{"unchanged", "K=same\n", "same", "same", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(envPath, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			s.Set("K", tc.value)
			if got, changed := s.Refresh(envPath, "K"); got != tc.want || changed != tc.changed {
				t.Fatalf("Refresh = %q %v, want %q %v", got, changed, tc.want, tc.changed)
			}
		})
	}
	if _, changed := s.Refresh(filepath.Join(t.TempDir(), "missing.env"), "K"); changed {
		t.Fatal("missing env file must not report a change")
	}
}

func TestRefreshDoesNotMutateEnv(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), "routre.env")
	if err := os.WriteFile(envPath, []byte("MUTATE_KEY=fileval\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MUTATE_KEY", "shellval")
	s := New()
	s.Set("MUTATE_KEY", "shellval")
	s.Refresh(envPath, "MUTATE_KEY")
	if got := os.Getenv("MUTATE_KEY"); got != "shellval" {
		t.Fatalf("process env mutated to %q", got)
	}
}
