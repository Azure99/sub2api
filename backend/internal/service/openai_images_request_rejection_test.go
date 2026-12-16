//go:build unit

package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type imagesRejectionSSEDispatch struct {
	eventName string
	eventID   string
	data      string
}

func readImagesRejectionSSEDispatches(t *testing.T, wire string) []imagesRejectionSSEDispatch {
	t.Helper()
	var dispatches []imagesRejectionSSEDispatch
	var dataLines []string
	eventName := ""
	eventID := ""
	normalizedWire := strings.ReplaceAll(wire, "\r\n", "\n")
	physicalLines := strings.Split(normalizedWire, "\n")
	if strings.HasSuffix(normalizedWire, "\n") {
		physicalLines = physicalLines[:len(physicalLines)-1]
	}
	for _, line := range physicalLines {
		if line == "" {
			if len(dataLines) > 0 {
				if eventName == "" {
					eventName = "message"
				}
				dispatches = append(dispatches, imagesRejectionSSEDispatch{
					eventName: eventName,
					eventID:   eventID,
					data:      strings.Join(dataLines, "\n"),
				})
			}
			dataLines = nil
			eventName = ""
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "data":
			dataLines = append(dataLines, value)
		case "event":
			eventName = value
		case "id":
			eventID = value
		case "retry":
		default:
			// EventSource ignores fields it does not recognize.
		}
	}
	// EOF discards pending data; only a physical blank line dispatches an event.
	return dispatches
}

func decodeImagesRejectionJSON(t *testing.T, payload string) gjson.Result {
	t.Helper()
	var document any
	require.NoError(t, json.Unmarshal([]byte(payload), &document), "each dispatched value must be a complete JSON document: %s", payload)
	return gjson.Parse(payload)
}
