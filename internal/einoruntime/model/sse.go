package model

import (
	"bufio"
	"io"
	"strings"
)

type sseEvent struct {
	Event string
	Data  string
}

// readSSE reads Server-Sent Events using bufio.Reader (no 64KB scanner cap)
// and invokes fn for each completed event. Returning false or an error stops
// iteration cleanly.
func readSSE(r io.Reader, fn func(sseEvent) error) error {
	br := bufio.NewReaderSize(r, 32*1024)
	var (
		eventName string
		dataLines []string
	)
	dispatch := func() error {
		if len(dataLines) == 0 && eventName == "" {
			return nil
		}
		ev := sseEvent{
			Event: eventName,
			Data:  strings.Join(dataLines, "\n"),
		}
		eventName = ""
		dataLines = dataLines[:0]
		if ev.Data == "" {
			return nil
		}
		return fn(ev)
	}

	for {
		line, err := br.ReadString('\n')
		if err != nil && err != io.EOF {
			return err
		}
		// Strip trailing \r\n or \n.
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")

		if line == "" {
			if dErr := dispatch(); dErr != nil {
				return dErr
			}
			if err == io.EOF {
				return nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			// SSE comment / keepalive frame.
		} else if field, val, ok := strings.Cut(line, ":"); ok {
			val = strings.TrimPrefix(val, " ")
			switch field {
			case "event":
				eventName = val
			case "data":
				dataLines = append(dataLines, val)
			}
		}
		if err == io.EOF {
			return dispatch()
		}
	}
}
