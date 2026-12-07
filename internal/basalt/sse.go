package basalt

import (
	"bufio"
	"bytes"
	"io"
	"strings"
)

// sseEvent is one parsed server-sent event. Comment lines (": keep-alive")
// surface as events with Comment set so callers can reset stall timers.
type sseEvent struct {
	Event   string
	Data    []byte
	Comment bool
}

type sseReader struct {
	sc *bufio.Scanner
}

func newSSEReader(r io.Reader) *sseReader {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	return &sseReader{sc: sc}
}

// Next returns the next event, or io.EOF.
func (s *sseReader) Next() (sseEvent, error) {
	var ev sseEvent
	var data bytes.Buffer
	have := false
	for s.sc.Scan() {
		line := s.sc.Text()
		if line == "" {
			if have {
				ev.Data = data.Bytes()
				return ev, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			if !have {
				return sseEvent{Comment: true}, nil
			}
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			ev.Event, have = value, true
		case "data":
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(value)
			have = true
		}
	}
	if err := s.sc.Err(); err != nil {
		return sseEvent{}, err
	}
	if have {
		ev.Data = data.Bytes()
		return ev, nil
	}
	return sseEvent{}, io.EOF
}
