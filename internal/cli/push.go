package cli

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"pipeshare/internal/store"
)

const (
	batchLines    = 1000
	batchBytes    = 4 << 20 // well under the server's 32 MiB request limit
	maxBufBytes   = 64 << 20
	flushEvery    = 500 * time.Millisecond
	drainTimeout  = 10 * time.Second
	maxLineWarns  = 5
	maxRetryDelay = 10 * time.Second
)

// pusher reads stdin into a bounded buffer and sends batches in the background.
// Reading stdin never waits on the network, so the producer is never blocked.
// With an empty stream name it routes each row by its "_stream" field.
type pusher struct {
	c      *client
	stream string
	tee    bool
	cap    int

	mu      sync.Mutex
	buf     []entry
	bufSize int // bytes in buf
	eof     bool
	eofAt   time.Time
	wake    chan struct{}
	dropped int
	skipped int
	lines   int
	fatal   error
}

type entry struct {
	stream string
	data   []byte
}

type pushSummary struct {
	Stream  string         `json:"stream,omitempty"`
	Streams map[string]int `json:"streams,omitempty"` // rows sent per stream
	Sent    int            `json:"sent"`
	Skipped int            `json:"skipped"`
	Dropped int            `json:"dropped"`
	Unsent  int            `json:"unsent"`
	URL     string         `json:"url,omitempty"`
	Error   string         `json:"error,omitempty"`
}

func runPush(c *client, stream string, tee bool, bufCap int, asJSON bool) int {
	if stream != "" && !store.ValidName(stream) {
		fmt.Fprintf(os.Stderr, "error: invalid stream name %q\nhint: use 1-128 characters from A-Z a-z 0-9 . _ -\n", stream)
		return exitUsage
	}
	p := &pusher{c: c, stream: stream, tee: tee, cap: bufCap, wake: make(chan struct{}, 1)}
	done := make(chan pushSummary)
	go func() { done <- p.send() }()
	p.read(os.Stdin)
	sum := <-done

	if sum.Sent == 0 && sum.Error == "" && sum.Unsent == 0 {
		sum.Error = "no valid JSON rows on stdin"
	}
	if asJSON {
		b, _ := json.Marshal(sum)
		fmt.Println(string(b))
	} else {
		target := stream
		if stream == "" {
			target = fmt.Sprintf("%d streams,", len(sum.Streams))
		}
		msg := fmt.Sprintf("ok %s %d rows sent", target, sum.Sent)
		if sum.Error != "" || sum.Unsent > 0 {
			msg = fmt.Sprintf("failed %s %d rows sent, %d unsent", target, sum.Sent, sum.Unsent)
		}
		if sum.Skipped > 0 {
			msg += fmt.Sprintf(", %d invalid lines skipped", sum.Skipped)
		}
		if sum.Dropped > 0 {
			msg += fmt.Sprintf(", %d dropped (buffer full)", sum.Dropped)
		}
		if sum.URL != "" {
			msg += " " + sum.URL
		}
		fmt.Fprintln(os.Stderr, msg)
		if sum.Error != "" {
			fmt.Fprintln(os.Stderr, "error:", sum.Error)
		}
	}
	switch {
	case errors.As(p.fatal, new(*netErr)):
		return exitUnreachable
	case sum.Error != "" || sum.Unsent > 0:
		return exitUsage
	}
	return exitOK
}

func (p *pusher) read(r io.Reader) {
	br := bufio.NewReaderSize(r, 1<<16)
	out := bufio.NewWriter(os.Stdout)
	var line []byte
	tooLong := false
	for {
		// ReadSlice returns chunks of at most the buffer size, so memory per
		// line stays bounded even if a producer never writes a newline.
		chunk, err := br.ReadSlice('\n')
		if p.tee && len(chunk) > 0 {
			out.Write(chunk)
			if br.Buffered() == 0 {
				out.Flush()
			}
		}
		if !tooLong {
			if len(line)+len(chunk) > store.MaxLine+1 {
				tooLong, line = true, nil
			} else {
				line = append(line, chunk...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if tooLong {
			p.skip(fmt.Errorf("line longer than %d bytes; upload large content with `pipeshare upload`", store.MaxLine))
		} else if len(line) > 0 {
			p.add(line)
		}
		line, tooLong = nil, false
		if err != nil {
			break
		}
	}
	out.Flush()
	p.mu.Lock()
	p.eof, p.eofAt = true, time.Now()
	p.mu.Unlock()
	p.signal()
}

// skip records an invalid line; the producer is never stopped for bad input.
func (p *pusher) skip(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lines++
	p.skipLocked(err)
}

func (p *pusher) skipLocked(err error) {
	p.skipped++
	if p.skipped <= maxLineWarns {
		fmt.Fprintf(os.Stderr, "pipeshare: line %d skipped: %v\n", p.lines, err)
	} else if p.skipped == maxLineWarns+1 {
		fmt.Fprintln(os.Stderr, "pipeshare: more invalid lines; further warnings suppressed")
	}
}

func (p *pusher) add(line []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lines++
	stream := p.stream
	if stream == "" && len(bytes.TrimSpace(line)) > 0 {
		var err error
		if stream, line, err = splitStream(line); err != nil {
			p.skipLocked(err)
			return
		}
	}
	obj, _, err := store.ParseLine(line)
	if err != nil {
		p.skipLocked(err)
		return
	}
	if obj == nil {
		return
	}
	p.buf = append(p.buf, entry{stream, obj})
	p.bufSize += len(obj)
	for len(p.buf) > p.cap || p.bufSize > maxBufBytes {
		if p.dropped == 0 {
			fmt.Fprintln(os.Stderr, "pipeshare: buffer full (server slow or unreachable); dropping oldest lines")
		}
		p.bufSize -= len(p.buf[0].data)
		p.buf = p.buf[1:]
		p.dropped++
	}
	if len(p.buf) >= batchLines {
		p.signal()
	}
}

func (p *pusher) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// take removes the next batch: consecutive rows of one stream, capped by
// lines and bytes. Rows of each stream keep their order.
func (p *pusher) take() (stream string, batch [][]byte, eof bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n, size := 0, 0
	for n < len(p.buf) && n < batchLines && p.buf[n].stream == p.buf[0].stream &&
		(n == 0 || size+len(p.buf[n].data) <= batchBytes) {
		size += len(p.buf[n].data) + 1
		batch = append(batch, p.buf[n].data)
		n++
	}
	if n > 0 {
		stream = p.buf[0].stream
	}
	p.buf = p.buf[n:]
	p.bufSize -= size - n
	return stream, batch, p.eof && len(p.buf) == 0
}

// splitStream removes the "_stream" field from a JSON object line (keeping
// the other fields in order) and returns its value: the target stream.
func splitStream(line []byte) (string, []byte, error) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' || !json.Valid(line) {
		return "", nil, errors.New("expected a JSON object (one per line)")
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.Token() // {
	var out bytes.Buffer
	out.WriteByte('{')
	stream, found := "", false
	for dec.More() {
		kt, _ := dec.Token()
		key, _ := kt.(string)
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return "", nil, err
		}
		if key == "_stream" {
			if json.Unmarshal(val, &stream) != nil {
				return "", nil, errors.New(`"_stream" must be a string`)
			}
			found = true
			continue
		}
		if out.Len() > 1 {
			out.WriteByte(',')
		}
		kb, _ := json.Marshal(key)
		out.Write(kb)
		out.WriteByte(':')
		out.Write(val)
	}
	out.WriteByte('}')
	if !found {
		return "", nil, errors.New(`missing "_stream" (without a stream argument, push routes each row by its "_stream" field)`)
	}
	if !store.ValidName(stream) {
		return "", nil, fmt.Errorf("invalid _stream %q (use 1-128 characters from A-Z a-z 0-9 . _ -)", stream)
	}
	return stream, out.Bytes(), nil
}

func (p *pusher) send() pushSummary {
	sum := pushSummary{Stream: p.stream, Streams: map[string]int{}}
	producer := randHex(6)
	n := 0
	tick := time.NewTicker(flushEvery)
	defer tick.Stop()
	for {
		stream, batch, last := p.take()
		if len(batch) > 0 && p.fatal == nil && p.pastDrain() {
			p.setFatal(fmt.Errorf("gave up sending %d s after input ended", int(drainTimeout.Seconds())))
		}
		if len(batch) > 0 {
			if p.fatal != nil {
				sum.Unsent += len(batch) // keep draining stdin, discard
			} else if err := p.post(stream, batch, fmt.Sprintf("%s:%d", producer, n), &sum); err != nil {
				p.setFatal(err)
				sum.Unsent += len(batch)
			} else {
				n++
			}
		}
		if last {
			break
		}
		if len(batch) < batchLines {
			select {
			case <-tick.C:
			case <-p.wake:
			}
		}
	}
	p.mu.Lock()
	sum.Skipped, sum.Dropped = p.skipped, p.dropped
	p.mu.Unlock()
	if p.fatal != nil {
		sum.Error = p.fatal.Error()
	}
	if p.stream != "" {
		sum.Streams = nil
	}
	return sum
}

// setFatal stops sending and reports the error right away: with an endless
// producer (tail -F) the end-of-input summary would never be printed.
func (p *pusher) setFatal(err error) {
	p.fatal = err
	fmt.Fprintf(os.Stderr, "pipeshare: error: %v\npipeshare: no longer sending; still reading stdin so the producer isn't blocked\n", err)
}

// pastDrain reports whether stdin ended more than drainTimeout ago.
func (p *pusher) pastDrain() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.eofAt.IsZero() && time.Since(p.eofAt) > drainTimeout
}

// post sends one batch, retrying transient failures with backoff. Client
// errors (4xx) are returned immediately; transient ones are retried until
// stdin has ended and the drain timeout has passed.
// Batch numbers come from one counter shared by all streams, so they also
// increase within each stream, as the server's idempotency check requires.
func (p *pusher) post(stream string, batch [][]byte, key string, sum *pushSummary) error {
	body := bytes.Join(batch, []byte{'\n'})
	delay := 500 * time.Millisecond
	warned := false
	for {
		var resp struct {
			URL string `json:"url"`
		}
		err := p.c.do("POST", "/api/streams/"+stream, body, map[string]string{"Pipeshare-Batch": key, "Content-Type": "application/x-ndjson"}, &resp)
		if err == nil {
			sum.Sent += len(batch)
			sum.Streams[stream] += len(batch)
			if p.stream != "" {
				sum.URL = p.c.url(resp.URL)
			}
			if warned {
				fmt.Fprintln(os.Stderr, "pipeshare: reconnected")
			}
			return nil
		}
		var ae *apiErr
		if errors.As(err, &ae) && ae.Status < 500 || p.pastDrain() {
			return err
		}
		if !warned {
			fmt.Fprintf(os.Stderr, "pipeshare: send failed, retrying: %v\n", firstLine(err.Error()))
			warned = true
		}
		time.Sleep(delay)
		delay = min(delay*2, maxRetryDelay)
	}
}

func firstLine(s string) string {
	if i := bytes.IndexByte([]byte(s), '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}
