package scenarioorchestrator

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/fatih/color"
	"github.com/stretchr/testify/require"
)

func TestGraphLogWriterPrefixesCompleteLinesAndKeepsRawLog(t *testing.T) {
	var terminal bytes.Buffer
	var logFile bytes.Buffer
	var outputMu sync.Mutex
	w := newGraphLogWriter("node-a", &terminal, &outputMu)
	tee := io.MultiWriter(&logFile, w)

	_, err := tee.Write([]byte("first"))
	require.NoError(t, err)
	require.Empty(t, terminal.String(), "incomplete lines should wait for more output")
	_, err = tee.Write([]byte(" line\nsecond line\nlast line"))
	require.NoError(t, err)
	require.NoError(t, w.Flush())

	prefix := color.GreenString("[node-a]") + " > "
	require.Equal(t, prefix+"first line\n"+prefix+"second line\n"+prefix+"last line", terminal.String())
	require.Equal(t, "first line\nsecond line\nlast line", logFile.String())
}

func TestGraphLogWritersSerializeConcurrentLines(t *testing.T) {
	const linesPerNode = 100
	var terminal bytes.Buffer
	var outputMu sync.Mutex
	writers := []*graphLogWriter{
		newGraphLogWriter("node-a", &terminal, &outputMu),
		newGraphLogWriter("node-b", &terminal, &outputMu),
	}

	var wg sync.WaitGroup
	for nodeIndex, writer := range writers {
		wg.Add(1)
		go func(nodeIndex int, writer *graphLogWriter) {
			defer wg.Done()
			for line := range linesPerNode {
				if _, err := fmt.Fprintf(writer, "line-%d-%d\n", nodeIndex, line); err != nil {
					t.Errorf("writing graph log line failed: %v", err)
					return
				}
			}
		}(nodeIndex, writer)
	}
	wg.Wait()

	outputLines := strings.Split(strings.TrimSuffix(terminal.String(), "\n"), "\n")
	require.Len(t, outputLines, linesPerNode*len(writers))
	for _, line := range outputLines {
		require.True(t, strings.HasPrefix(line, color.GreenString("[node-a]")+" > ") || strings.HasPrefix(line, color.GreenString("[node-b]")+" > "), "unexpected or interleaved output line: %q", line)
	}
}
