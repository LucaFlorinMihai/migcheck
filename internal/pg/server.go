// Package pg runs a disposable Postgres server through the docker command.
package pg

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrDockerUnavailable means that the docker command is missing or that the
// Docker daemon does not answer.
var ErrDockerUnavailable = errors.New("docker is unavailable")

const (
	daemonTimeout  = 20 * time.Second
	createTimeout  = time.Minute
	readyTimeout   = time.Minute
	removeTimeout  = time.Minute
	attemptTimeout = 5 * time.Second
)

// dockerRun runs "docker run". Tests replace it to make it fail.
var dockerRun = docker

// Server is a Postgres server in a throwaway container.
type Server struct {
	container string // ID of the container, empty once it has been removed
	port      string // port published on 127.0.0.1
	password  string // password of the postgres user
}

// Start runs postgres:<version> and waits until it accepts TCP connections.
// The caller must call Stop. If Start fails, it leaves no container behind.
func Start(ctx context.Context, version string) (_ *Server, err error) {
	if err := checkDocker(ctx); err != nil {
		return nil, err
	}
	image := "postgres:" + version
	if err := pullIfMissing(ctx, image); err != nil {
		return nil, fmt.Errorf("pull %s: %w", image, err)
	}

	s := &Server{password: rand.Text()}
	// Named, so that it can be removed even if docker run does not report its ID.
	name := "migcheck-" + strings.ToLower(rand.Text())
	// docker run is not tied to ctx: killing the command halfway could leave a
	// container whose ID we never learned. The image is already here, so it is quick.
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createTimeout)
	defer cancel()
	// The password goes through the environment to stay off the command line.
	// The default shared memory can be too small for parallel index builds.
	out, err := dockerRun(runCtx, []string{"POSTGRES_PASSWORD=" + s.password}, nil,
		"run", "-d", "--rm", "--name", name, "--shm-size=256m", "-p", "127.0.0.1::5432",
		"--label", "migcheck=1", "-e", "POSTGRES_PASSWORD", image)
	if err != nil {
		// The container may exist all the same, and --rm only removes one that ran.
		return nil, errors.Join(fmt.Errorf("start %s: %w", image, err), remove(name))
	}
	s.container = strings.TrimSpace(out)
	defer func() {
		if err != nil {
			err = errors.Join(err, s.Stop())
		}
	}()

	out, err = docker(ctx, nil, nil, "port", s.container, "5432/tcp")
	if err != nil {
		return nil, fmt.Errorf("find the published port: %w", err)
	}
	address, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if _, s.port, err = net.SplitHostPort(address); err != nil {
		return nil, fmt.Errorf("find the published port: %w", err)
	}
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// DSN returns the connection string for the database db.
func (s *Server) DSN(db string) string {
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword("postgres", s.password),
		Host:     net.JoinHostPort("127.0.0.1", s.port),
		Path:     "/" + db,
		RawQuery: "sslmode=disable",
	}
	return u.String()
}

// Psql runs a script in the database db with psql, which understands the
// commands that pg_dump writes. Each entry of vars becomes a psql variable.
// It stops at the first failing statement.
func (s *Server) Psql(ctx context.Context, db, sql string, vars map[string]string) error {
	args := []string{"exec", "-i", s.container,
		"psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", db}
	for name, value := range vars {
		args = append(args, "-v", name+"="+value)
	}
	if _, err := docker(ctx, nil, strings.NewReader(sql), args...); err != nil {
		return fmt.Errorf("psql: %w", err)
	}
	return nil
}

// CreateDB creates the database name as a copy of template, or an empty
// database if template is "".
func (s *Server) CreateDB(ctx context.Context, name, template string) error {
	query := "CREATE DATABASE " + pgx.Identifier{name}.Sanitize()
	if template != "" {
		query += " TEMPLATE " + pgx.Identifier{template}.Sanitize()
	}
	if err := s.exec(ctx, query); err != nil {
		return fmt.Errorf("create database %s: %w", name, err)
	}
	return nil
}

// DropDB drops the database name, closing any connections to it.
func (s *Server) DropDB(ctx context.Context, name string) error {
	query := "DROP DATABASE " + pgx.Identifier{name}.Sanitize() + " WITH (FORCE)"
	if err := s.exec(ctx, query); err != nil {
		return fmt.Errorf("drop database %s: %w", name, err)
	}
	return nil
}

// Stop removes the container and its data. It takes no context, so that it
// still works after the caller's context is cancelled. Calling it again does
// nothing.
func (s *Server) Stop() error {
	if s.container == "" {
		return nil
	}
	if err := remove(s.container); err != nil {
		return err
	}
	s.container = ""
	return nil
}

// remove removes a container by name or ID, if there is one.
func remove(container string) error {
	ctx, cancel := context.WithTimeout(context.Background(), removeTimeout)
	defer cancel()
	// -v also removes the data volume that the image declares.
	_, err := docker(ctx, nil, nil, "rm", "-f", "-v", container)
	if err != nil && !strings.Contains(err.Error(), "No such container") {
		return fmt.Errorf("remove container %s: %w", container, err)
	}
	return nil
}

// exec runs one statement in the postgres database.
func (s *Server) exec(ctx context.Context, query string) error {
	conn, err := pgx.Connect(ctx, s.DSN("postgres"))
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, query)
	return err
}

// waitReady waits until the server answers over TCP. The image first starts a
// temporary server that only listens on a Unix socket, so an answer over TCP
// comes from the real one.
func (s *Server) waitReady(ctx context.Context) error {
	waitCtx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	for {
		attemptCtx, cancelAttempt := context.WithTimeout(waitCtx, attemptTimeout)
		err := s.exec(attemptCtx, "SELECT 1")
		cancelAttempt()
		if err == nil {
			return nil
		}
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("postgres did not answer within %s: %w", readyTimeout, err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func checkDocker(ctx context.Context) error {
	checkCtx, cancel := context.WithTimeout(ctx, daemonTimeout)
	defer cancel()
	_, err := docker(checkCtx, nil, nil, "version", "--format", "{{.Server.Version}}")
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	default:
		return fmt.Errorf("%w: install or start Docker: %w", ErrDockerUnavailable, err)
	}
}

func pullIfMissing(ctx context.Context, image string) error {
	if _, err := docker(ctx, nil, nil, "image", "inspect", image); err == nil {
		return nil
	}
	_, err := docker(ctx, nil, nil, "pull", "-q", image)
	return err
}

// docker runs the docker command with env added to the environment and returns
// its standard output. The error carries what the command wrote to stderr.
func docker(ctx context.Context, env []string, stdin io.Reader, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &stdout, &stderr
	// Do not wait forever for child processes that keep the pipes open.
	cmd.WaitDelay = 5 * time.Second
	// Ctrl+C must reach only this program, which then removes the container:
	// a docker command killed halfway can leave it behind.
	detach(cmd)
	if err := cmd.Run(); err != nil {
		// A command killed by ctx only reports the signal.
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		if message := strings.TrimSpace(stderr.String()); message != "" {
			return "", fmt.Errorf("%s: %w", message, err)
		}
		return "", err
	}
	return stdout.String(), nil
}
