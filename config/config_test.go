package config

import "testing"

// TestEnvOr: env-var fallback semantics for the plain env vars.
func TestEnvOr(t *testing.T) {
	if got := EnvOr("WEBTEST_UNSET_VAR", "def"); got != "def" {
		t.Errorf("EnvOr = %q, want def", got)
	}
	t.Setenv("WEBTEST_SET_VAR", "val")
	if got := EnvOr("WEBTEST_SET_VAR", "def"); got != "val" {
		t.Errorf("EnvOr = %q, want val", got)
	}
}
