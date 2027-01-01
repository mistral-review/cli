package securefs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestReadFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	want := []byte("{\"formatVersion\":1}\n")
	if err := os.WriteFile(path, want, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("ReadFile = %q, want %q", got, want)
	}
}

func TestReadFileEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("ReadFile = %d bytes, want 0", len(got))
	}
}

// TestReadFileMissing pins the os.ReadFile error contract that callers rely
// on: a missing file must match errors.Is(err, os.ErrNotExist) and
// os.IsNotExist so LoadOrNew-style fallbacks keep working on every platform,
// and the error must be an *os.PathError like os.ReadFile returns.
func TestReadFileMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.json")
	_, err := ReadFile(path)
	if err == nil {
		t.Fatal("ReadFile on a missing file succeeded")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("errors.Is(err, os.ErrNotExist) = false for %v", err)
	}
	if !os.IsNotExist(err) {
		t.Fatalf("os.IsNotExist(err) = false for %v", err)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("errors.As(err, *os.PathError) = false for %T %v", err, err)
	}
}

// TestReadFileInvalidPath pins that an invalid path (here: an embedded NUL
// byte, which no OS path may contain) is reported as an *os.PathError on every
// platform, like os.ReadFile does, instead of a bare formatted error.
func TestReadFileInvalidPath(t *testing.T) {
	_, err := ReadFile(filepath.Join(t.TempDir(), "bad\x00path"))
	if err == nil {
		t.Fatal("ReadFile on an invalid path succeeded")
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("errors.As(err, *os.PathError) = false for %T %v", err, err)
	}
}

// TestReadFileConcurrentWithAtomicRename hammers ReadFile while another
// goroutine renames new versions over the same path. Every read must return
// one complete version, never a partial or mixed file, and no rename may
// fail. On Windows this exercises both required pieces together: the
// delete-sharing open in read_windows.go (Go's default os.ReadFile share mode,
// FILE_SHARE_READ|FILE_SHARE_WRITE only, makes any replace fail with
// "Access is denied" while a reader holds the file open) and the POSIX
// replace in rename_windows.go (MoveFileEx alone still fails with open
// handles even when they share delete — real Windows CI, PR #28 run
// 53120012724).
func TestReadFileConcurrentWithAtomicRename(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")
	versions := []string{
		"{\"iteration\":0,\"payload\":\"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\"}",
		"{\"iteration\":1,\"payload\":\"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\"}",
	}
	writeVersion := func(i int) error {
		tmp, err := os.CreateTemp(dir, ".tmp-readfile-test-*")
		if err != nil {
			return err
		}
		name := tmp.Name()
		defer func() { _ = os.Remove(name) }() // best-effort cleanup; after a successful rename it no longer exists
		if _, err := tmp.WriteString(versions[i%len(versions)]); err != nil {
			_ = tmp.Close() // error path: the write error is the one reported
			return err
		}
		if err := tmp.Close(); err != nil {
			return err
		}
		return AtomicRename(name, target)
	}
	if err := writeVersion(0); err != nil {
		t.Fatalf("initial write: %v", err)
	}

	start := make(chan struct{})
	stop := make(chan struct{})
	errCh := make(chan error, 8)

	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		<-start
		for i := 1; i <= 200; i++ {
			if err := writeVersion(i); err != nil {
				errCh <- fmt.Errorf("rename iteration %d: %w", i, err)
				return
			}
		}
	}()

	var readers sync.WaitGroup
	for r := 0; r < 4; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			<-start
			for {
				select {
				case <-stop:
					return
				default:
				}
				data, err := ReadFile(target)
				if err != nil {
					errCh <- fmt.Errorf("read: %w", err)
					return
				}
				s := string(data)
				if s != versions[0] && s != versions[1] {
					errCh <- fmt.Errorf("read observed a partial or mixed file: %q", s)
					return
				}
			}
		}()
	}

	close(start)
	writer.Wait()
	close(stop)
	readers.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}
