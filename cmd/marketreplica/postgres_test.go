package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

// admin is a connection string of a PostgreSQL server that the tests may
// create databases on.
var admin string

// TestMain starts a PostgreSQL server for the tests, or uses the one that
// MARKETREPLICA_TEST_DATABASE names. In a process that a test started to crash
// it is the replica itself.
func TestMain(m *testing.M) {
	if when := os.Getenv("MARKETREPLICA_TEST_CRASH"); when != "" {
		o, err := parse(os.Args[1:])
		if err == nil {
			err = run(context.Background(), o, crash(when))
		}
		log.Fatal(err)
	}
	log.SetOutput(io.Discard)
	os.Exit(func() int {
		admin = os.Getenv("MARKETREPLICA_TEST_DATABASE")
		if admin == "" {
			dsn, stop, err := startPostgres()
			if err != nil {
				fmt.Println("no PostgreSQL server for these tests:", err)
			}
			defer stop()
			admin = dsn
		}
		return m.Run()
	}())
}

// crash ends the process right before or after a commit, "before:4" for the
// fourth one after the start.
func crash(when string) func(*store) {
	kind, count, _ := strings.Cut(when, ":")
	left, err := strconv.Atoi(count)
	if err != nil {
		log.Fatal(err)
	}
	return func(s *store) {
		hook := func() {
			if left--; left == 0 {
				os.Exit(3)
			}
		}
		if kind == "before" {
			s.beforeCommit = hook
		} else {
			s.afterCommit = hook
		}
	}
}

func startPostgres() (dsn string, stop func(), err error) {
	stop = func() {}
	found, _ := filepath.Glob("/usr/lib/postgresql/*/bin/pg_ctl")
	if path, err := exec.LookPath("pg_ctl"); err == nil {
		found = append(found, path)
	}
	if len(found) == 0 {
		return "", stop, fmt.Errorf("pg_ctl is not installed")
	}
	bin := filepath.Dir(found[len(found)-1])
	dir, err := os.MkdirTemp("", "marketreplica")
	if err != nil {
		return "", stop, err
	}
	stop = func() { os.RemoveAll(dir) }
	// The server refuses to run as root.
	attributes := &syscall.SysProcAttr{}
	if os.Getuid() == 0 {
		u, err := user.Lookup("postgres")
		if err != nil {
			return "", stop, err
		}
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		attributes.Credential = &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}
		if err := os.Chown(dir, uid, gid); err != nil {
			return "", stop, err
		}
	}
	run := func(name string, args ...string) error {
		cmd := exec.Command(filepath.Join(bin, name), args...)
		cmd.Dir, cmd.SysProcAttr = dir, attributes
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s: %w: %s", name, err, out)
		}
		return nil
	}
	port := freePort()
	data := filepath.Join(dir, "data")
	if err := run("initdb", "-D", data, "-U", "postgres", "-A", "trust", "-E", "UTF8", "--locale=C"); err != nil {
		return "", stop, err
	}
	options := fmt.Sprintf("-c listen_addresses=127.0.0.1 -c port=%d -c unix_socket_directories=%s", port, dir)
	if err := run("pg_ctl", "-D", data, "-w", "-l", filepath.Join(dir, "log"), "-o", options, "start"); err != nil {
		return "", stop, err
	}
	stop = func() {
		_ = run("pg_ctl", "-D", data, "-m", "immediate", "stop")
		os.RemoveAll(dir)
	}
	return fmt.Sprintf("host=127.0.0.1 port=%d user=postgres sslmode=disable", port), stop, nil
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// databases counts the databases of this run, so that no two share a name.
var databases atomic.Int64

// database makes an empty database and returns how to reach it.
func database(t *testing.T) string {
	t.Helper()
	if admin == "" {
		t.Skip("needs PostgreSQL")
	}
	db, err := sql.Open("postgres", admin)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	name := fmt.Sprintf("replica_%d", databases.Add(1))
	if _, err := db.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	return admin + " dbname=" + name
}
