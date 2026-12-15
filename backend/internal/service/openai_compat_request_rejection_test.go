//go:build unit

package service

import (
	"bufio"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Decode the actual wire data using SSE field joining, independently of the
// gateway's compatibility reader, then require one complete JSON per dispatch.
func decodeCompatRejectionDispatches(t *testing.T, body string) []map[string]any {
	t.Helper()
	var dispatches []map[string]any
	var dataLines []string
	scanner := bufio.NewScanner(strings.NewReader(body))
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if len(dataLines) > 0 {
				data := strings.Join(dataLines, "\n")
				if data != "[DONE]" {
					var value map[string]any
					require.NoError(t, json.Unmarshal([]byte(data), &value), "invalid dispatch: %q", data)
					dispatches = append(dispatches, value)
				}
			}
			dataLines = nil
			continue
		}
		field, value, found := strings.Cut(line, ":")
		if found && field == "data" {
			dataLines = append(dataLines, strings.TrimPrefix(value, " "))
		}
	}
	require.NoError(t, scanner.Err())
	require.Empty(t, dataLines, "terminal dispatch must end with an empty line")
	return dispatches
}
