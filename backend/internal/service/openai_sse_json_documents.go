package service

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

const (
	maxOpenAIConcatenatedJSONDocuments = 16
	maxOpenAIConcatenatedJSONBytes     = 16 * 1024 * 1024
)

// splitOpenAIConcatenatedJSONDocuments recognizes the narrow corruption shape
// produced when multiple complete Responses events arrive in one transport
// message. Other malformed payloads are left untouched for normal error paths.
func splitOpenAIConcatenatedJSONDocuments(payload []byte) ([][]byte, bool) {
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 || len(payload) > maxOpenAIConcatenatedJSONBytes || json.Valid(payload) {
		return nil, false
	}

	decoder := json.NewDecoder(bytes.NewReader(payload))
	documents := make([][]byte, 0, 2)
	for {
		var raw json.RawMessage
		err := decoder.Decode(&raw)
		if err != nil {
			if err == io.EOF && len(documents) > 1 {
				return documents, true
			}
			return nil, false
		}
		raw = bytes.TrimSpace(raw)
		var envelope struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return nil, false
		}
		eventType := strings.TrimSpace(envelope.Type)
		if eventType == "" || strings.ContainsAny(eventType, "\r\n") {
			return nil, false
		}
		if len(documents) == maxOpenAIConcatenatedJSONDocuments {
			return nil, false
		}
		documents = append(documents, raw)
	}
}

type openAISSEJSONDocumentScanner struct {
	scanner           *bufio.Scanner
	onReadLine        func()
	pending           []string
	current           string
	declaredEventType string
	frameLines        []string
	// Returned fast-path data is no longer in frameLines, but may still need
	// this physical frame's final metadata before its dispatch is closed.
	frameDataReturned bool
}

// The supplied scanner retains its existing bounded split, including the
// configured aggregate event limit and the dynamic first-output line guard.
func newOpenAISSEJSONDocumentScanner(scanner *bufio.Scanner, onReadLine func()) *openAISSEJSONDocumentScanner {
	return &openAISSEJSONDocumentScanner{scanner: scanner, onReadLine: onReadLine}
}

func (s *openAISSEJSONDocumentScanner) Scan() bool {
	for {
		if len(s.pending) > 0 {
			s.current = s.pending[0]
			s.pending = s.pending[1:]
			return true
		}
		if s.scanner == nil || !s.scanner.Scan() {
			if s.scanner != nil && s.scanner.Err() != nil {
				s.frameLines = nil
				s.declaredEventType = ""
				s.frameDataReturned = false
				return false
			}
			if len(s.frameLines) == 0 {
				return false
			}
			s.queueCompleteFrame()
			continue
		}
		if s.onReadLine != nil {
			s.onReadLine()
		}
		line := s.scanner.Text()
		if len(s.frameLines) > 0 {
			s.frameLines = append(s.frameLines, line)
			if line == "" {
				s.queueCompleteFrame()
			}
			continue
		}
		if line == "" {
			s.declaredEventType = ""
			s.frameDataReturned = false
		}
		if eventType, named := extractOpenAISSEEventLine(line); named {
			s.declaredEventType = eventType
			if eventType == "error" || eventType == "response.failed" {
				s.frameLines = append(s.frameLines, line)
				continue
			}
		}
		data, dataLine := extractOpenAISSEDataLine(line)
		if !dataLine || strings.TrimSpace(data) == "" || strings.TrimSpace(data) == "[DONE]" {
			if dataLine {
				s.frameDataReturned = true
			}
			s.current = line
			return true
		}
		valid := json.Valid([]byte(data))
		trimmedData := strings.TrimSpace(data)
		startsJSON := strings.HasPrefix(trimmedData, "{") || strings.HasPrefix(trimmedData, "[")
		if isOpenAISSERequestRejectionCandidate([]byte(data)) || (!valid && startsJSON) {
			s.frameLines = append(s.frameLines, line)
			continue
		}
		s.frameDataReturned = true
		s.current = line
		return true
	}
}

// queueCompleteFrame only rewrites data that had to wait for a complete
// failure frame or JSON value. Each generated dispatch inherits the whole
// frame's final event/id; other non-data fields retain their source order.
func (s *openAISSEJSONDocumentScanner) queueCompleteFrame() {
	rawLines := s.frameLines
	s.frameLines = nil
	prefixDataReturned := s.frameDataReturned
	s.frameDataReturned = false
	metadata := readOpenAISSEFrameMetadata(rawLines)
	if metadata.EventLine == "" && s.declaredEventType != "" {
		metadata.EventType = s.declaredEventType
		metadata.EventLine = "event: " + s.declaredEventType
	}
	s.declaredEventType = ""
	var dataLines []string
	var dataPositions []int
	for position, line := range rawLines {
		if data, dataLine := extractOpenAISSEDataLine(line); dataLine {
			dataLines = append(dataLines, data)
			dataPositions = append(dataPositions, position)
		}
	}
	// Complete ordinary data already emitted through the line fast path with
	// the same frame metadata before ending that dispatch.
	var rewritten []string
	if prefixDataReturned {
		if metadata.EventLine != "" {
			rewritten = append(rewritten, metadata.EventLine)
		}
		if metadata.IDLine != "" {
			rewritten = append(rewritten, metadata.IDLine)
		}
		rewritten = append(rewritten, "")
	}
	appendPreservedFields := func(lines []string) {
		for _, line := range lines {
			if isOpenAISSEFrameEventOrIDField(line) {
				continue
			}
			if isOpenAICompatDoneSentinelLine(line) && len(rewritten) > 0 && rewritten[len(rewritten)-1] != "" {
				rewritten = append(rewritten, "")
			}
			rewritten = append(rewritten, line)
		}
	}
	appendDispatchMetadata := func(document []byte, repairedDocumentIndex int) {
		eventLine := metadata.EventLine
		if repairedDocumentIndex > 0 {
			// The existing concatenated-document repair names subsequent
			// protocol events independently of the first document's event.
			eventLine = "event: " + resolveOpenAIHTTPEventType(document, metadata.EventType)
		}
		if eventLine != "" {
			rewritten = append(rewritten, eventLine)
		}
		if metadata.IDLine != "" {
			rewritten = append(rewritten, metadata.IDLine)
		}
	}
	nextRawLine := 0
	valueCount := 0
	valid := true
	forEachOpenAISSEDataValue(dataLines, func(value openAISSEDataValue) {
		if !valid {
			return
		}
		documents := [][]byte{value.Payload}
		if !json.Valid(value.Payload) {
			var repaired bool
			documents, repaired = splitOpenAIConcatenatedJSONDocuments(value.Payload)
			if !repaired {
				valid = false
				return
			}
		}
		firstPosition := dataPositions[value.FirstDataLine]
		lastPosition := dataPositions[value.FirstDataLine+value.DataLineCount-1]
		appendPreservedFields(rawLines[nextRawLine:firstPosition])
		for documentIndex, document := range documents {
			if valueCount > 0 {
				rewritten = append(rewritten, "")
			}
			appendDispatchMetadata(document, documentIndex)
			var compact bytes.Buffer
			if err := json.Compact(&compact, document); err != nil {
				valid = false
				return
			}
			rewritten = append(rewritten, "data: "+compact.String())
			valueCount++
		}
		for position := firstPosition; position <= lastPosition; position++ {
			if _, dataLine := extractOpenAISSEDataLine(rawLines[position]); !dataLine {
				appendPreservedFields(rawLines[position : position+1])
			}
		}
		nextRawLine = lastPosition + 1
	})
	if !valid || valueCount == 0 {
		s.pending = rawLines
		return
	}
	appendPreservedFields(rawLines[nextRawLine:])
	if rewritten[len(rewritten)-1] != "" {
		rewritten = append(rewritten, "")
	}
	s.pending = rewritten
}

func (s *openAISSEJSONDocumentScanner) Text() string {
	return s.current
}

func (s *openAISSEJSONDocumentScanner) Err() error {
	if s.scanner == nil {
		return nil
	}
	return s.scanner.Err()
}
