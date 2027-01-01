//go:build unix

package main

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/solomonsealed/copc-go/las"
)

// filesIn returns the files below a directory with their contents.
func filesIn(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			files[path] = "a directory"
			return nil
		}
		data, err := os.ReadFile(path)
		files[path] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// A translate that is told to stop removes the points it spilled and its unfinished
// output, and leaves alone what was there before: an older output, and files with names
// like its own. It ends through the signal, as shells expect. The input comes from a
// server that never answers for the last points, so the signal always finds the command at
// work, with points in its temporary directory.
func TestInterruptedTranslate(t *testing.T) {
	p := las.NewPoints(6, 0, las.All, 200_000)
	for i := range p.Len() {
		p.X[i], p.Y[i], p.Z[i] = int32(i%1000), int32(i/1000), int32(i%97)
	}
	h := &las.Header{VersionMajor: 1, VersionMinor: 4, Format: 6, RecordLength: 30, Scale: [3]float64{1, 1, 1}, GlobalEncoding: las.EncodingWKT}
	var file las.MemoryOutput
	w, err := las.NewWriter(&file, h, []las.VLR{{UserID: las.ProjectionUserID, RecordID: las.WKTRecordID, Data: []byte("WKT\x00")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WritePoints(p); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	stalled := make(chan struct{}, 1)
	last := fmt.Sprintf("-%d", len(file.Data)-1) // the end of the last batch's range
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("Range"), last) {
			stalled <- struct{}{}
			<-r.Context().Done()
			return
		}
		http.ServeContent(rw, r, "in.las", time.Time{}, strings.NewReader(string(file.Data)))
	}))
	defer srv.Close()

	for _, c := range []struct {
		name  string
		send  []syscall.Signal
		nohup bool // SIGHUP is ignored from the start
		temp  bool // in a directory of its own
	}{
		{name: "Ctrl-C", send: []syscall.Signal{syscall.SIGINT}},
		{name: "SIGTERM", send: []syscall.Signal{syscall.SIGTERM}, temp: true},
		{name: "a closed terminal", send: []syscall.Signal{syscall.SIGHUP}},
		{name: "a closed terminal, under nohup", send: []syscall.Signal{syscall.SIGHUP, syscall.SIGTERM}, nohup: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if !c.nohup && signal.Ignored(c.send[0]) {
				t.Skipf("the test ignores %v, and so would the command: it runs under nohup or in the background", c.send[0])
			}
			dir := t.TempDir()
			out := filepath.Join(dir, "out.copc.laz")
			for name, data := range map[string]string{
				"out.copc.laz": "an older output", "out.copc.laz.tmp-1": "another's", ".copc-build-1/points": "another's", "temp/file": "another's",
			} {
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			before := filesIn(t, dir)
			args := []string{"translate", "-memory", "2000000", srv.URL + "/in.las", out}
			if c.temp {
				args = append([]string{"translate", "-temp", filepath.Join(dir, "temp")}, args[1:]...)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0])
			if c.nohup {
				cmd = exec.CommandContext(ctx, "sh", "-c", `trap "" HUP; exec "$0"`, os.Args[0])
			}
			cmd.Env = append(os.Environ(), "COPC_ARGS="+strings.Join(args, "\n"))
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-stalled:
			case <-ctx.Done():
				cmd.Wait()
				t.Fatal("the command did not get to the last points")
			}
			// The command asks for the last points before it is done with the others.
			for n := 0; n < len(before)+10; time.Sleep(time.Millisecond) {
				if ctx.Err() != nil {
					t.Fatalf("only %d files and directories are there to remove", n-len(before))
				}
				n = 0
				filepath.WalkDir(dir, func(string, fs.DirEntry, error) error {
					n++
					return nil
				})
			}
			for _, s := range c.send {
				if err := cmd.Process.Signal(s); err != nil {
					t.Error(err)
				}
			}
			cmd.Wait()
			if s := cmd.ProcessState.Sys().(syscall.WaitStatus); s.Signal() != c.send[len(c.send)-1] {
				t.Errorf("the command ended with %v", cmd.ProcessState)
			}
			if after := filesIn(t, dir); !maps.Equal(after, before) {
				for path := range after {
					if _, ok := before[path]; !ok {
						t.Errorf("left behind: %s", path)
					}
				}
				for path := range before {
					if after[path] != before[path] {
						t.Errorf("changed or gone: %s", path)
					}
				}
			}
		})
	}
}
