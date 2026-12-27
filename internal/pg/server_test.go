package pg

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestStartWithoutDocker(t *testing.T) {
	tests := []struct {
		name, variable, value string
	}{
		{"no docker command", "PATH", ""},
		{"daemon does not answer", "DOCKER_HOST", "tcp://127.0.0.1:1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(tt.variable, tt.value)

			s, err := Start(context.Background(), "17")
			if err == nil {
				s.Stop()
				t.Fatal("Start succeeded, want an error")
			}
			if !errors.Is(err, ErrDockerUnavailable) {
				t.Errorf("error = %v, want ErrDockerUnavailable", err)
			}
			if !strings.Contains(err.Error(), "install or start Docker") {
				t.Errorf("error = %q, want it to tell the user what to do", err)
			}
		})
	}
}

func TestDSNEscapesDatabaseName(t *testing.T) {
	s := &Server{port: "5433", password: "secret"}
	const name = `a b?c#d%e"f`

	config, err := pgx.ParseConfig(s.DSN(name))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}

	if config.Database != name {
		t.Errorf("database = %q, want %q", config.Database, name)
	}
	if config.Host != "127.0.0.1" || config.Port != 5433 {
		t.Errorf("address = %s:%d, want 127.0.0.1:5433", config.Host, config.Port)
	}
}
