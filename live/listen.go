package live

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/url"
	"time"
)

const (
	// silence is how long a connection may say nothing. The other side pings
	// every 25 seconds.
	silence = 60 * time.Second
	// The wait before dialling again doubles from the first to the last.
	retryFirst = time.Second
	retryLast  = 30 * time.Second
	// retryUnsupported is the wait after a 404.
	retryUnsupported = time.Minute
	// quietFailures is how many failures in a row a deployment explains.
	quietFailures = 3
	// maxLine bounds one frame.
	maxLine = 16 << 20
)

var (
	// ErrNotSupported: the other service is older and has no such stream. It
	// answers 404, or a page instead of a stream.
	ErrNotSupported = errors.New("live: the service has no such stream")
	// ErrSilent: nothing came for a minute, not even a ping.
	ErrSilent = errors.New("live: the stream is silent")
)

// Message is one frame as it was received.
type Message struct {
	// Kind names what changed. Ignore one you do not know: a newer service
	// may send more.
	Kind string
	// ID and Row are the row; Row is nil when it is Gone.
	ID   string
	Row  json.RawMessage
	Gone bool
	// IDs are the ids of a touched kind (Hub.Touch); then there is no row.
	IDs []string
}

// State is the rows that a connection's state holds: their ids by kind.
type State map[string]map[string]bool

// Has reports whether the row is in the state.
func (s State) Has(kind, id string) bool { return s[kind][id] }

// ListenOptions configure Listen.
type ListenOptions struct {
	// URL is the stream's, with its query.
	URL string
	// HTTP dials, with the caller's bearer: httpx.NewClient(tokens), which
	// also takes a new token after a 401. Its Timeout is not used.
	HTTP *http.Client
	// Frame gets each frame, those of the state too. The calls come one at a
	// time, in order; one that takes long holds the stream up, and the other
	// side ends it after 10 seconds.
	Frame func(Message)
	// Ready is called when the state is complete, after each connect. A row
	// held from before that is not in it has ended.
	Ready func(State)
	// Lost is called when a connection ends or cannot be made, each time, with
	// the reason: what is held may be out of date until the next Ready. A
	// stream also ends in good order, with io.EOF, when the token expires or
	// the other side is deployed. ErrNotSupported: use another way meanwhile.
	Lost func(error)
	// Log defaults to slog.Default().
	Log *slog.Logger
}

// Listen reads the stream of another service until ctx ends, and connects
// again whenever it breaks. It returns nil after ctx, or at once an error for
// options that cannot work. No callback runs after it returned.
func Listen(ctx context.Context, opts ListenOptions) error {
	u, err := url.Parse(opts.URL)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return errors.New("live: ListenOptions.URL is no http or https address")
	}
	if opts.HTTP == nil || opts.Frame == nil {
		return errors.New("live: ListenOptions needs HTTP and Frame")
	}
	dialler := *opts.HTTP
	dialler.Timeout = 0
	opts.HTTP = &dialler
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	log = log.With("host", u.Host, "path", u.Path)

	told := false // that it is away
	for failures := 0; ; failures++ {
		connected, err := connect(ctx, opts, func() {
			if told {
				log.Info("the live stream is back")
			}
			told = false
		})
		if ctx.Err() != nil {
			return nil
		}
		if connected {
			failures = 0
		}
		if opts.Lost != nil {
			opts.Lost(err)
		}
		unsupported := errors.Is(err, ErrNotSupported)
		switch {
		case connected || told: // it ends with each token
			log.Debug("the live stream ended", "error", err)
		case unsupported:
			told = true
			log.Info("the service has no live stream yet; it is asked again each minute")
		case failures < quietFailures:
			log.Debug("the live stream cannot be opened yet", "error", err)
		default:
			told = true
			log.Warn("the live stream cannot be opened; it is tried again", "error", err)
		}
		wait := time.NewTimer(pause(failures, unsupported))
		select {
		case <-ctx.Done():
			wait.Stop()
			return nil
		case <-wait.C:
		}
	}
}

// pause is the wait after so many failures in a row, between half of it and
// the whole, so that not everybody dials at once.
func pause(failures int, unsupported bool) time.Duration {
	d := min(retryFirst<<min(failures, 10), retryLast)
	if unsupported {
		d = retryUnsupported
	}
	return d/2 + rand.N(d/2)
}

// connect reads one connection to its end. connected: its state was complete.
func connect(ctx context.Context, opts ListenOptions, back func()) (connected bool, err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	quiet := time.AfterFunc(silence, func() { cancel(ErrSilent) })
	defer quiet.Stop()
	defer func() {
		if cause := context.Cause(ctx); err != nil && cause != nil {
			err = cause
		}
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, opts.URL, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Accept-Encoding", "identity") // compressed, it would be held back
	req.Header.Set("Cache-Control", "no-cache")
	res, err := opts.HTTP.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	media, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	switch {
	case res.StatusCode == http.StatusNotFound:
		return false, ErrNotSupported
	case res.StatusCode != http.StatusOK:
		return false, fmt.Errorf("live: the service answered %d", res.StatusCode)
	case media != "text/event-stream":
		return false, ErrNotSupported // the web app's page, for a path nobody has
	}

	state := State{}
	lines := bufio.NewScanner(&watched{r: res.Body, quiet: quiet})
	lines.Buffer(nil, maxLine)
	var data []byte
	for lines.Scan() {
		line := lines.Bytes()
		if rest, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			data = append(data, rest...)
			continue
		}
		if len(line) > 0 || len(data) == 0 {
			continue // another field or a comment, or the end of nothing
		}
		// The end of a frame. One that breaks off before it is not used.
		var e envelope
		if err := json.Unmarshal(data, &e); err != nil {
			return connected, fmt.Errorf("live: a frame is not readable: %w", err)
		}
		data = data[:0]
		if ctx.Err() != nil {
			return connected, ctx.Err()
		}
		switch e.Kind {
		case kindPing:
		case kindReady:
			connected = true
			back()
			if opts.Ready != nil {
				opts.Ready(state)
			}
			state = nil
		default:
			if state != nil {
				state.note(e)
			}
			opts.Frame(Message{Kind: e.Kind, ID: e.ID, Row: e.Row, Gone: e.Gone, IDs: e.IDs})
		}
	}
	if err := lines.Err(); err != nil {
		return connected, err
	}
	return connected, io.EOF
}

func (s State) note(e envelope) {
	switch {
	case e.ID == "":
	case e.Gone:
		delete(s[e.Kind], e.ID)
	default:
		if s[e.Kind] == nil {
			s[e.Kind] = map[string]bool{}
		}
		s[e.Kind][e.ID] = true
	}
}

// watched lets quiet run only while a read waits for the other side, not
// while a callback works.
type watched struct {
	r     io.Reader
	quiet *time.Timer
}

func (w *watched) Read(p []byte) (int, error) {
	w.quiet.Reset(silence)
	defer w.quiet.Stop()
	return w.r.Read(p)
}
