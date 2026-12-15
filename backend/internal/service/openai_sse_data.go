package service

import (
	"strings"

	"github.com/tidwall/gjson"
)

type openAISSEDataAccumulator struct {
	lines []string
}

type openAISSEDataValue struct {
	Payload       []byte
	FirstDataLine int
	DataLineCount int
}

// The final event and valid id fields apply to the whole physical SSE frame,
// including fields placed after data. An explicit empty field differs from an
// absent field.
type openAISSEFrameMetadata struct {
	EventType string
	EventLine string
	IDLine    string
}

func readOpenAISSEFrameMetadata(rawLines []string) openAISSEFrameMetadata {
	var metadata openAISSEFrameMetadata
	for _, rawLine := range rawLines {
		line := strings.TrimRight(rawLine, "\r\n")
		if eventType, eventField := extractOpenAISSEEventLine(line); eventField {
			metadata.EventType = eventType
			metadata.EventLine = line
		}
		if (line == "id" || strings.HasPrefix(line, "id:")) && !strings.ContainsRune(line, '\x00') {
			metadata.IDLine = line
		}
	}
	return metadata
}

func isOpenAISSEFrameEventOrIDField(rawLine string) bool {
	line := strings.TrimRight(rawLine, "\r\n")
	if line == "event" || strings.HasPrefix(line, "event:") {
		return true
	}
	return (line == "id" || strings.HasPrefix(line, "id:")) && !strings.ContainsRune(line, '\x00')
}

// A flat error may use type for its business classification. Its declared
// error event supplies the protocol context; a real Responses event keeps its
// own type when several compatible data values share one physical frame.
func resolveOpenAIHTTPEventType(payload []byte, declaredEventType string) string {
	payloadType := strings.TrimSpace(gjson.GetBytes(payload, "type").String())
	if payloadType == "error" || strings.HasPrefix(payloadType, "response.") {
		return payloadType
	}
	declaredEventType = strings.TrimSpace(declaredEventType)
	if declaredEventType == "error" || declaredEventType == "response.failed" {
		return declaredEventType
	}
	return effectiveOpenAISSEEventType(payload, declaredEventType)
}

func isOpenAISSERequestRejectionCandidate(payload []byte) bool {
	payloadType := strings.TrimSpace(gjson.GetBytes(payload, "type").String())
	if payloadType == "error" || payloadType == "response.failed" {
		return true
	}
	if strings.HasPrefix(payloadType, "response.") {
		return false
	}
	for _, path := range []string{"code", "error.code", "response.error.code"} {
		if isOpenAIRequestRejectionCode(gjson.GetBytes(payload, path).String()) {
			return true
		}
	}
	return false
}

func (a *openAISSEDataAccumulator) AddLine(line string, fn func([]byte)) {
	if fn == nil {
		return
	}
	trimmedLine := strings.TrimRight(line, "\r\n")
	if data, ok := extractOpenAISSEDataLine(trimmedLine); ok {
		a.lines = append(a.lines, data)
		return
	}
	if strings.TrimSpace(trimmedLine) == "" {
		a.Flush(fn)
	}
}

func (a *openAISSEDataAccumulator) Flush(fn func([]byte)) {
	if fn == nil || len(a.lines) == 0 {
		return
	}
	emitOpenAISSEDataPayloads(a.lines, fn)
	clear(a.lines)
	a.lines = a.lines[:0]
}

func forEachOpenAISSEDataPayload(body string, fn func([]byte)) {
	if fn == nil || strings.TrimSpace(body) == "" {
		return
	}
	var acc openAISSEDataAccumulator
	for _, line := range strings.Split(body, "\n") {
		acc.AddLine(line, fn)
	}
	acc.Flush(fn)
}

func forEachOpenAISSEFrame(body string, fn func(string, []byte)) {
	if fn == nil || strings.TrimSpace(body) == "" {
		return
	}
	var parser openAICompatSSEFrameParser
	emit := func(frame openAICompatSSEFrame, ok bool) {
		if !ok {
			return
		}
		emitOpenAISSEDataPayloads(strings.Split(frame.Data, "\n"), func(data []byte) {
			eventType := resolveOpenAIHTTPEventType(data, frame.EventType)
			fn(eventType, data)
		})
	}
	for _, line := range strings.Split(body, "\n") {
		emit(parser.AddLine(strings.TrimRight(line, "\r")))
	}
	emit(parser.Finish())
}

func emitOpenAISSEDataPayloads(lines []string, fn func([]byte)) {
	if fn == nil {
		return
	}
	forEachOpenAISSEDataValue(lines, func(value openAISSEDataValue) {
		fn(value.Payload)
	})
}

func forEachOpenAISSEDataValue(lines []string, fn func(openAISSEDataValue)) {
	if fn == nil || len(lines) == 0 {
		return
	}
	emit := func(data string, firstLine, lineCount int) {
		data = strings.TrimSpace(data)
		if data == "" || data == "[DONE]" {
			return
		}
		fn(openAISSEDataValue{Payload: []byte(data), FirstDataLine: firstLine, DataLineCount: lineCount})
	}
	if len(lines) == 1 {
		emit(lines[0], 0, 1)
		return
	}
	joined := strings.Join(lines, "\n")
	if gjson.Valid(joined) {
		emit(joined, 0, len(lines))
		return
	}
	for index, line := range lines {
		emit(line, index, 1)
	}
}
