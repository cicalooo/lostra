package llm

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
)

// ParseSSE reads a Server-Sent Events stream from r and invokes onData for each
// dispatched event payload. It uses bufio.Reader so arbitrarily large JSON
// payloads and split multi-byte UTF-8 sequences are reassembled cleanly before
// JSON decoding, and terminates cleanly on "[DONE]".
func ParseSSE(ctx context.Context, r io.Reader, onData func(data []byte) error) error {
	return ParseSSEWithHeartbeat(ctx, r, onData, nil)
}

// ParseSSEWithHeartbeat reads an SSE stream and invokes onActivity whenever any
// stream line (including SSE keepalive comments like `: ping`) arrives.
func ParseSSEWithHeartbeat(ctx context.Context, r io.Reader, onData func(data []byte) error, onActivity func(isKeepalive bool)) error {
	if r == nil {
		return errors.New("llm: SSE reader is nil")
	}
	if onData == nil {
		return errors.New("llm: SSE callback is nil")
	}

	br := bufio.NewReaderSize(r, 64*1024)
	var dataBuf bytes.Buffer

	flush := func() (done bool, err error) {
		if dataBuf.Len() == 0 {
			return false, nil
		}
		payload := bytes.TrimSpace(dataBuf.Bytes())
		dataBuf.Reset()
		if len(payload) == 0 {
			return false, nil
		}
		if bytes.Equal(payload, []byte("[DONE]")) {
			return true, nil
		}
		if err := onData(payload); err != nil {
			return false, err
		}
		return false, nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			trimmedLine := strings.TrimRight(string(line), "\r\n")
			if onActivity != nil {
				onActivity(trimmedLine == "" || strings.HasPrefix(trimmedLine, ":"))
			}
			if trimmedLine == "" {
				done, fErr := flush()
				if fErr != nil {
					return fErr
				}
				if done {
					return nil
				}
			} else if !strings.HasPrefix(trimmedLine, ":") {
				if strings.HasPrefix(trimmedLine, "data:") {
					val := strings.TrimPrefix(trimmedLine, "data:")
					val = strings.TrimPrefix(val, " ")
					if dataBuf.Len() > 0 {
						dataBuf.WriteByte('\n')
					}
					dataBuf.WriteString(val)
				}
			}
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				_, fErr := flush()
				return fErr
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
	}
}
