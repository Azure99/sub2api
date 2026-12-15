//go:build unit

package service

import (
	"bufio"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func scanOpenAIFailureFrameLines(t *testing.T, body string) []string {
	t.Helper()
	scanner := bufio.NewScanner(strings.NewReader(body))
	scanner.Split(newBoundedSSESplit(nil, defaultMaxLineSize, nil))
	documents := newOpenAISSEJSONDocumentScanner(scanner, nil)
	var lines []string
	for documents.Scan() {
		lines = append(lines, documents.Text())
	}
	require.NoError(t, documents.Err())
	return lines
}

func TestOpenAISSEScannerAssemblesNamedMultilineFailureAtEOF(t *testing.T) {
	input := "event: error\r\n" +
		"id: rejection-id\r\n" +
		"data: {\r\n" +
		": keep metadata\r\n" +
		`data: "code":"inference_hook_denied",` + "\r\n" +
		`data: "message":"request denied"` + "\r\n" +
		"data: }"
	lines := scanOpenAIFailureFrameLines(t, input)
	wire := strings.Join(lines, "\n") + "\n"
	dispatches := decodeCompatRejectionDispatches(t, wire)
	require.Len(t, dispatches, 1)
	require.Equal(t, "inference_hook_denied", dispatches[0]["code"])
	require.Contains(t, wire, "event: error\n")
	require.Contains(t, wire, "id: rejection-id\n")
	require.Contains(t, wire, ": keep metadata\n")
	var dataLines []string
	for _, line := range lines {
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, line)
		}
	}
	require.Len(t, dataLines, 1, "the existing Responses reader consumes one complete JSON per data line")
}

func TestOpenAISSEScannerDispatchesIndependentFailureDataValuesInOrder(t *testing.T) {
	input := "event: error\n" +
		"id: failure-values\n" +
		`data: {"code":"invalid_prompt","message":"same"}` + "\n" +
		": between values\n" +
		`data: {"code":"invalid_prompt","message":"same"}` + "\n" +
		`data: {"code":"bio_policy","message":"last"}` + "\n\n"
	wire := strings.Join(scanOpenAIFailureFrameLines(t, input), "\n") + "\n"
	dispatches := decodeCompatRejectionDispatches(t, wire)
	require.Len(t, dispatches, 3)
	require.Equal(t, "invalid_prompt", dispatches[0]["code"])
	require.Equal(t, "invalid_prompt", dispatches[1]["code"])
	require.Equal(t, "bio_policy", dispatches[2]["code"])
	require.Contains(t, wire, "id: failure-values\n")
	require.Contains(t, wire, ": between values\n")
	require.Equal(t, 3, strings.Count(wire, "event: error\n"))
}

func TestOpenAISSEScannerKeepsCompleteNormalLinesOnFastPath(t *testing.T) {
	input := ": heartbeat\n\n" +
		"event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","delta":"hello"}` + "\n" +
		`data: {"type":"response.output_text.delta","delta":"again"}` + "\n\n" +
		"data: [DONE]\n\n"
	scanner := bufio.NewScanner(strings.NewReader(input))
	scanner.Split(newBoundedSSESplit(nil, defaultMaxLineSize, nil))
	readLines := 0
	documents := newOpenAISSEJSONDocumentScanner(scanner, func() { readLines++ })
	var output []string
	for documents.Scan() {
		output = append(output, documents.Text())
		require.Equal(t, len(output), readLines, "normal lines must not wait for another physical line")
	}
	require.NoError(t, documents.Err())
	require.Equal(t, input, strings.Join(output, "\n")+"\n")
}

func TestOpenAISSEScannerAggregationKeepsConfiguredFrameLimit(t *testing.T) {
	cfg := &config.Config{Gateway: config.GatewayConfig{SSEEventMaxLines: 2}}
	input := "event: error\n" +
		"data: {\n" +
		`data: "code":"invalid_prompt"` + "\n" +
		"data: }\n\n"
	scanner := bufio.NewScanner(strings.NewReader(input))
	scanner.Split(newBoundedSSESplit(cfg, defaultMaxLineSize, nil))
	documents := newOpenAISSEJSONDocumentScanner(scanner, nil)
	require.False(t, documents.Scan(), "a bounded partial frame must not become a complete failure")
	require.ErrorIs(t, documents.Err(), errSSETransportLimit)
	require.ErrorIs(t, documents.Err(), bufio.ErrTooLong)
}

func TestOpenAISSEScannerKeepsDoneSeparateFromRewrittenFailure(t *testing.T) {
	input := "event: error\n" +
		`data: {"code":"invalid_prompt","message":"request denied"}` + "\n" +
		"data: [DONE]\n\n"
	wire := strings.Join(scanOpenAIFailureFrameLines(t, input), "\n") + "\n"
	dispatches := decodeCompatRejectionDispatches(t, wire)
	require.Len(t, dispatches, 1)
	require.Equal(t, "invalid_prompt", dispatches[0]["code"])
	require.Contains(t, wire, "\n\ndata: [DONE]\n\n")
}
