package shell

import (
	"io"
	"os"
	"sync"
)

// sealWriter forwards writes to w until it is sealed and then discards
// them. mvdan.cc/sh returns from Runner.Run while a background job
// (`cmd &`) and os/exec's output copier may still be writing to the
// Runner's stdout and stderr, so a caller that reads a bytes.Buffer after
// Run would race with those writes. Sealing the writers when Run returns
// makes the buffer the caller's alone from then on; output a background
// job produces later is discarded.
type sealWriter struct {
	mu     sync.Mutex
	w      io.Writer
	sealed bool
}

func newSealWriter(w io.Writer) *sealWriter { return &sealWriter{w: w} }

func (s *sealWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed {
		return len(p), nil
	}
	return s.w.Write(p)
}

// seal stops forwarding. It waits for a write in progress to finish.
func (s *sealWriter) seal() {
	s.mu.Lock()
	s.sealed = true
	s.mu.Unlock()
}

// stdinPipe feeds r to the interpreter through an os.Pipe that Crush owns.
// mvdan.cc/sh copies a non-*os.File stdin into a pipe of its own with an
// untracked goroutine and never closes that pipe, so a command that does
// not read all of a large input left the goroutine and two file
// descriptors behind for good. Here both pipe ends are closed when the
// command finishes, which ends the copy.
type stdinPipe struct {
	r, w *os.File
	done chan struct{}
}

// newStdinPipe returns r unchanged (and a nil pipe) when r is nil or
// already a file; otherwise it starts copying r into a new pipe whose read
// end is returned for the interpreter.
func newStdinPipe(r io.Reader) (io.Reader, *stdinPipe, error) {
	if r == nil {
		return nil, nil, nil
	}
	if _, ok := r.(*os.File); ok {
		return r, nil, nil
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	p := &stdinPipe{r: pr, w: pw, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		_, _ = io.Copy(pw, r)
		_ = pw.Close()
	}()
	return pr, p, nil
}

// close closes both ends, which makes a copy blocked on a full pipe fail,
// and waits for the copy goroutine to return. Children that inherited the
// read end keep their own descriptor and see end of input.
func (p *stdinPipe) close() {
	if p == nil {
		return
	}
	_ = p.r.Close()
	_ = p.w.Close()
	<-p.done
}
