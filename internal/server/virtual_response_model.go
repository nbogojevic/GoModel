package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/labstack/echo/v5"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/streaming"
)

// withVirtualResponseModel sits outside dispatch and cache capture, so it
// changes only client-visible bytes, including replies replayed from cache.
func withVirtualResponseModel(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		w := &virtualResponseModelWriter{ResponseWriter: c.Response(), context: c}
		c.SetResponse(w)
		if err := next(c); err != nil {
			return err
		}
		return w.finish()
	}
}

var errUnreadableChatReply = errors.New("cannot rewrite virtual model ID in unreadable chat reply")

type virtualResponseModelWriter struct {
	http.ResponseWriter
	context  *echo.Context
	prepared bool
	model    string // JSON-encoded virtual model ID; empty when not rewriting
	events   *streaming.EventScanner
	failed   bool
}

func (w *virtualResponseModelWriter) prepare(code int) {
	if w.prepared {
		return
	}
	w.prepared = true
	resolution := currentRequestModelResolution(w.context)
	if code != http.StatusOK || resolution == nil || resolution.VirtualModelID == "" {
		return
	}
	header := w.Header()
	if isSSEContentType(header) {
		w.events = &streaming.EventScanner{MaxEventBytes: streaming.MaxObservedEventBytes, AnyLineEnding: true}
	} else if !isJSONContentType(header) {
		return
	}
	// Encoding a string cannot fail. Unlike strconv.Quote this always uses
	// JSON escapes, including for any control characters.
	model, _ := json.Marshal(resolution.VirtualModelID)
	w.model = string(model)
	deleteHeaderFold(header, "Content-Length")
}

func (w *virtualResponseModelWriter) WriteHeader(code int) {
	w.prepare(code)
	w.ResponseWriter.WriteHeader(code)
}

func (w *virtualResponseModelWriter) Write(p []byte) (int, error) {
	w.prepare(http.StatusOK)
	if w.model == "" {
		return w.ResponseWriter.Write(p)
	}
	if w.failed || hasContentEncoding(w.Header()) {
		w.failed = true
		return 0, errUnreadableChatReply
	}
	if w.events != nil {
		if err := w.writeEvents(w.events.Feed(p)); err != nil {
			w.failed = true
			return 0, err
		}
	} else {
		// The chat JSON serializer and buffered cache replay both send the
		// complete JSON response in a single Write.
		data, err := rewriteChatReplyModel(p, w.model)
		if err != nil {
			return 0, err
		}
		if _, err := w.ResponseWriter.Write(data); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (w *virtualResponseModelWriter) writeEvents(events []streaming.RawEvent) error {
	for _, ev := range events {
		if ev.Oversized {
			// Do not leak an unparsed fragment that may carry the backend ID.
			return errUnreadableChatReply
		}
		out := ev.Raw
		data := bytes.TrimSpace(ev.Data)
		if !ev.Comment && len(data) > 0 && !bytes.Equal(data, []byte("[DONE]")) {
			rewritten, err := rewriteChatReplyModel(ev.Data, w.model)
			if err != nil {
				return err
			}
			if !bytes.Equal(rewritten, ev.Data) {
				out = appendEventWithData(nil, ev.Raw, rewritten)
			}
		}
		if _, err := w.ResponseWriter.Write(out); err != nil {
			return err
		}
	}
	return nil
}

func (w *virtualResponseModelWriter) finish() error {
	if w.events == nil || w.failed {
		return nil
	}
	events := w.events.Flush()
	if len(events) == 0 {
		return nil
	}
	if err := w.writeEvents(events); err != nil {
		return err
	}
	w.Flush()
	return nil
}

func (w *virtualResponseModelWriter) Flush() {
	w.prepare(http.StatusOK)
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *virtualResponseModelWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Change only the top-level model value(s), keeping all other JSON bytes.
func rewriteChatReplyModel(data []byte, model string) ([]byte, error) {
	if !gjson.ValidBytes(data) {
		return nil, errUnreadableChatReply
	}
	root := gjson.ParseBytes(data)
	if !root.IsObject() {
		return data, nil
	}
	root.Index = len(data) - len(bytes.TrimLeft(data, " \t\r\n"))
	var edits []splice
	root.ForEach(func(key, value gjson.Result) bool {
		if key.Str == "model" && value.Raw != model {
			edits = append(edits, splice{from: value.Index, to: value.Index + len(value.Raw), text: model})
		}
		return true
	})
	if len(edits) == 0 {
		return data, nil
	}
	return applySplices(data, edits), nil
}
