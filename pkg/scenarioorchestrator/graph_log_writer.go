package scenarioorchestrator

import (
	"bytes"
	cryptorand "crypto/rand"
	"fmt"
	"io"
	"math/big"
	"sync"

	"github.com/fatih/color"
)

const maxGraphLogLineBytes = 8 * 1024

// graphLogWriter adds a node label to each complete line written to the
// terminal. outputMu is shared by all node writers so concurrent scenarios
// cannot interleave their output. The separate log file still receives the
// original, unprefixed bytes.
type graphLogWriter struct {
	nodeID     string
	labelColor color.Attribute
	output     io.Writer
	outputMu   *sync.Mutex
	mu         sync.Mutex
	pending    []byte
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
	for i := len(palette) - 1; i > 0; i-- {
		j, err := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			break
		}
		jIndex := int(j.Int64())
		palette[i], palette[jIndex] = palette[jIndex], palette[i]
	}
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

	inputLen := len(p)
	for len(p) > 0 {
		if len(w.pending) == maxGraphLogLineBytes {
			if p[0] == '\n' {
				w.pending = append(w.pending, p[0])
				p = p[1:]
				if err := w.writePendingLine(); err != nil {
					return inputLen - len(p), err
				}
				continue
			}
			if err := w.writePendingLine(); err != nil {
				return inputLen - len(p), err
			}
		}

		lineEnd := bytes.IndexByte(p, '\n')
		segmentLen := len(p)
		endsLine := lineEnd >= 0
		if endsLine {
			segmentLen = lineEnd + 1
		}

		for segmentLen > 0 {
			available := maxGraphLogLineBytes - len(w.pending)
			take := min(segmentLen, available)
			w.pending = append(w.pending, p[:take]...)
			p = p[take:]
			segmentLen -= take

			if len(w.pending) == maxGraphLogLineBytes && (segmentLen > 0 || endsLine) {
				if err := w.writePendingLine(); err != nil {
					return inputLen - len(p), err
				}
			} else if endsLine && segmentLen == 0 {
				if err := w.writePendingLine(); err != nil {
					return inputLen - len(p), err
				}
			}
		}
	}
	return inputLen, nil
}

func (w *graphLogWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) == 0 {
		return nil
	}
	return w.writePendingLine()
}

func (w *graphLogWriter) writeLine(line []byte) error {
	prefix := fmt.Sprintf("%s > ", color.New(w.labelColor).Sprintf("[%s]", w.nodeID))
	record := make([]byte, 0, len(prefix)+len(line))
	record = append(record, prefix...)
	record = append(record, line...)
	w.outputMu.Lock()
	defer w.outputMu.Unlock()
	n, err := w.output.Write(record)
	if err == nil && n != len(record) {
		return io.ErrShortWrite
	}
	return err
}

func (w *graphLogWriter) writePendingLine() error {
	line := append([]byte(nil), w.pending...)
	if len(line) > 0 && line[len(line)-1] != '\n' {
		line = append(line, '\n')
	}
	if err := w.writeLine(line); err != nil {
		return err
	}
	w.pending = nil
	return nil
}
