package config

import (
	"os"
	"testing"
)

// TestMain approves project files for the whole package. Nearly every test here
// writes a .pi-go file into a temp dir and checks what loading it produces;
// whether an unapproved file is loaded at all is a separate question, covered
// by the tests in trust_gate_test.go, which clear this override.
func TestMain(m *testing.M) {
	os.Setenv("PI_TRUST_PROJECT", "1")
	os.Exit(m.Run())
}
