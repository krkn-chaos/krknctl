package scenarioorchestrator

import (
	"bytes"
	"fmt"
	"io"
	"sync"

	"github.com/fatih/color"
)

// graphLogWriter adds a node label to each complete line written to the
// terminal. outputMu is shared by all node writers so concurrent scenarios
// cannot interleave their output. The separate log file still receives the
// original, unprefixed bytes.
type graphLogWriter struct {
	nodeID  string
	output  io.Writer
	outputMu *sync.Mutex
	mu      sync.Mutex
	pending []byte
}

func newGraphLogWriter(nodeID string, output io.Writer, outputMu *sync.Mutex) *graphLogWriter {
	return &graphLogWriter{nodeID: nodeID, output: output, outputMu: outputMu}
}

func (w *graphLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.pending = append(w.pending, p...)
	for {
		lineEnd := bytes.IndexByte(w.pending, '\n')
		if lineEnd < 0 {
			break
		}
		line := append([]byte(nil), w.pending[:lineEnd+1]...)
		w.pending = w.pending[lineEnd+1:]
		if err := w.writeLine(line); err != nil {
			return len(p), err
		}
	}
	return len(p), nil
}

func (w *graphLogWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) == 0 {
		return nil
	}
	line := append([]byte(nil), w.pending...)
	w.pending = nil
	return w.writeLine(line)
}

func (w *graphLogWriter) writeLine(line []byte) error {
	prefix := fmt.Sprintf("%s > ", color.GreenString("[%s]", w.nodeID))
	w.outputMu.Lock()
	defer w.outputMu.Unlock()
	if _, err := io.WriteString(w.output, prefix); err != nil {
		return err
	}
	_, err := w.output.Write(line)
	return err
}
