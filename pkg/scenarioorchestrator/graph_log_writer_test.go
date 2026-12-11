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
	w := newGraphLogWriter("node-a", color.FgBlue, &terminal, &outputMu)
	tee := io.MultiWriter(&logFile, w)

	_, err := tee.Write([]byte("first"))
	require.NoError(t, err)
	require.Empty(t, terminal.String(), "incomplete lines should wait for more output")
	_, err = tee.Write([]byte(" line\nsecond line\nlast line"))
	require.NoError(t, err)
	require.NoError(t, w.Flush())

	prefix := color.New(color.FgBlue).Sprint("[node-a]") + " > "
	require.Equal(t, prefix+"first line\n"+prefix+"second line\n"+prefix+"last line", terminal.String())
	require.Equal(t, "first line\nsecond line\nlast line", logFile.String())
}

func TestGraphLogWritersSerializeConcurrentLines(t *testing.T) {
	const linesPerNode = 100
	var terminal bytes.Buffer
	var outputMu sync.Mutex
	writers := []*graphLogWriter{
		newGraphLogWriter("node-a", color.FgCyan, &terminal, &outputMu),
		newGraphLogWriter("node-b", color.FgMagenta, &terminal, &outputMu),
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
		require.True(t,
			strings.HasPrefix(line, color.New(color.FgCyan).Sprint("[node-a]")+" > ") ||
				strings.HasPrefix(line, color.New(color.FgMagenta).Sprint("[node-b]")+" > "),
			"unexpected or interleaved output line: %q", line)
	}
}

func TestAssignGraphNodeColorsKeepsSingleNodeGreenAndSeparatesMultipleNodes(t *testing.T) {
	singleNodeColors := assignGraphNodeColors([]string{"node-a", "node-a"})
	require.Equal(t, color.FgGreen, singleNodeColors["node-a"])

	colorsByNode := assignGraphNodeColors([]string{"node-a", "node-b", "node-c", "node-a"})
	require.Len(t, colorsByNode, 3)
	uniqueColors := make(map[color.Attribute]struct{}, len(colorsByNode))
	for _, labelColor := range colorsByNode {
		uniqueColors[labelColor] = struct{}{}
	}
	require.Len(t, uniqueColors, 3, "colors should be distinct when the palette has enough choices")
}
