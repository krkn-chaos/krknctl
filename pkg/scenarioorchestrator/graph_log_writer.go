package scenarioorchestrator

import (
	"bytes"
	"fmt"
	"io"
	"math/rand"
	"sync"
	"time"

	"github.com/fatih/color"
)

// graphLogWriter adds a node label to each complete line written to the
// terminal. outputMu is shared by all node writers so concurrent scenarios
// cannot interleave their output. The separate log file still receives the
// original, unprefixed bytes.
type graphLogWriter struct {
	nodeID    string
	labelColor color.Attribute
	output    io.Writer
	outputMu  *sync.Mutex
	mu        sync.Mutex
	pending   []byte
}

func assignGraphNodeColors(nodeIDs []string) map[string]color.Attribute {
	uniqueIDs := make([]string, 0, len(nodeIDs))
	seen := make(map[string]struct{}, len(nodeIDs))
	for _, nodeID := range nodeIDs {
		if _, exists := seen[nodeID]; exists {
			continue
		}
		seen[nodeID] = struct{}{}
		uniqueIDs = append(uniqueIDs, nodeID)
	}

	colorsByNode := make(map[string]color.Attribute, len(uniqueIDs))
	if len(uniqueIDs) <= 1 {
		for _, nodeID := range uniqueIDs {
			colorsByNode[nodeID] = color.FgGreen
		}
		return colorsByNode
	}

	palette := []color.Attribute{
		color.FgRed, color.FgGreen, color.FgYellow, color.FgBlue,
		color.FgMagenta, color.FgCyan, color.FgWhite, color.FgHiRed,
		color.FgHiGreen, color.FgHiYellow, color.FgHiBlue, color.FgHiMagenta,
		color.FgHiCyan, color.FgHiWhite,
	}
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	rng.Shuffle(len(palette), func(i, j int) {
		palette[i], palette[j] = palette[j], palette[i]
	})
	for i, nodeID := range uniqueIDs {
		colorsByNode[nodeID] = palette[i%len(palette)]
	}
	return colorsByNode
}

func newGraphLogWriter(nodeID string, labelColor color.Attribute, output io.Writer, outputMu *sync.Mutex) *graphLogWriter {
	return &graphLogWriter{nodeID: nodeID, labelColor: labelColor, output: output, outputMu: outputMu}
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
	prefix := fmt.Sprintf("%s > ", color.New(w.labelColor).Sprintf("[%s]", w.nodeID))
	w.outputMu.Lock()
	defer w.outputMu.Unlock()
	if _, err := io.WriteString(w.output, prefix); err != nil {
		return err
	}
	_, err := w.output.Write(line)
	return err
}
