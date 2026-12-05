package main

import (
	"io"
	"strings"
	"testing"
)

func TestValidateImageArch(t *testing.T) {
	tests := []struct {
		arch string
		ok   bool
	}{
		{"amd64", true},
		{"arm64", true},
		{"", false},
		{"x86_64", false},
		{"aarch64", false},
		{"AMD64", false},
		{"386", false},
		{"linux/amd64", false},
	}
	for _, tt := range tests {
		err := validateImageArch(tt.arch)
		if (err == nil) != tt.ok {
			t.Errorf("validateImageArch(%q) = %v, want ok=%v", tt.arch, err, tt.ok)
		}
		if err != nil && !strings.Contains(err.Error(), "must be amd64 or arm64") {
			t.Errorf("validateImageArch(%q) error %q does not list the valid values", tt.arch, err)
		}
	}
}

func TestImageBuildCmd_arch(t *testing.T) {
	if got := newImageBuildCmd().Flags().Lookup("arch").DefValue; got != "amd64" {
		t.Errorf("--arch default = %q, want amd64", got)
	}

	// An invalid --arch is rejected before the config or AWS is touched.
	t.Setenv("HOME", t.TempDir())
	for _, arch := range []string{"x86_64", "arm", ""} {
		cmd := newImageBuildCmd()
		cmd.SetArgs([]string{"--lang", "python", "--env-hash", "abc123", "--dockerfile", "Dockerfile", "--arch", arch})
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "invalid --arch") {
			t.Errorf("--arch %q: error = %v, want invalid --arch", arch, err)
		}
	}
}
