//go:build integration

package pg

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

// A docker client that dies between creating and starting the container leaves
// it behind in the Created state, which --rm does not clean up.
func TestStartRemovesContainerWhenRunFails(t *testing.T) {
	failure := errors.New("the client died")
	var name, id string
	original := dockerRun
	t.Cleanup(func() {
		dockerRun = original
		if id != "" {
			// Only the container that this test created.
			if _, err := docker(context.Background(), nil, nil, "rm", "-f", "-v", id); err != nil {
				t.Log(err)
			}
		}
	})
	dockerRun = func(ctx context.Context, env []string, stdin io.Reader, args ...string) (string, error) {
		if i := slices.Index(args, "--name"); i >= 0 {
			name = args[i+1]
		}
		// The arguments of "run -d" without those two words.
		out, err := docker(ctx, env, stdin, append([]string{"create"}, args[2:]...)...)
		if err != nil {
			t.Errorf("docker create: %v", err)
		}
		id = strings.TrimSpace(out)
		return "", failure
	}

	s, err := Start(context.Background(), "17")

	if err == nil {
		s.Stop()
		t.Fatal("Start succeeded, want an error")
	}
	if !errors.Is(err, failure) {
		t.Errorf("error = %v, want the one of docker run", err)
	}
	if !strings.HasPrefix(name, "migcheck-") {
		t.Errorf("container name = %q, want it to start with migcheck-", name)
	}
	if containers(t, "id="+id) != "" {
		t.Errorf("container %s is still there", id)
	}
}
