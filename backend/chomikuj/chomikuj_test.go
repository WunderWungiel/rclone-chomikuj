// Test Chomikuj filesystem interface
package chomikuj_test

import (
	"strings"
	"testing"

	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/fstest/fstests"
	"github.com/wunderwungiel/rclone-chomikuj/backend/chomikuj"
)

// TestIntegration runs integration tests against the remote.
//
// It needs a real (throwaway) account configured as the remote
// TestChomikuj: and is run with
//
//	go test ./backend/chomikuj -remote TestChomikuj: -v -timeout 60m
//
// Without -remote, fstests would fail looking for a configured remote
// (and for the rclone source tree), so skip instead.
func TestIntegration(t *testing.T) {
	if *fstest.RemoteName == "" {
		t.Skip("Skipping integration tests: no -remote given (see docs/chomikuj.md)")
	}
	// The suite needs exact sizes from listings.
	remote, _, _ := strings.Cut(*fstest.RemoteName, ":")
	fstests.Run(t, &fstests.Opt{
		RemoteName: "TestChomikuj:",
		NilObject:  (*chomikuj.Object)(nil),
		ExtraConfig: []fstests.ExtraConfigItem{
			{Name: remote, Key: "exact_size", Value: "true"},
		},
	})
}
