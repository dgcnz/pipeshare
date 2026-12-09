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
	heartbeat     = time.Minute // the server counts a push as running for 3 min after it was last heard
)

// pusher reads stdin into a bounded buffer and sends batches in the background.
// Reading stdin never waits on the network, so the producer is never blocked.
type pusher struct {
	c      *client
	stream string
	tee    bool
	cap    int

	mu      sync.Mutex
	buf     [][]byte
	bufSize int // bytes in buf
	eof     bool
	eofAt   time.Time
	wake    chan struct{}
	dropped int
	skipped int
	lines   int
	fatal   error
}

type pushSummary struct {
	Stream  string `json:"stream"`
	Sent    int    `json:"sent"`
	Skipped int    `json:"skipped"`
	Dropped int    `json:"dropped"`
	Unsent  int    `json:"unsent"`
	URL     string `json:"url,omitempty"`
	Error   string `json:"error,omitempty"`
	// Refused: the server rejected the push before any batch was accepted
	// (stream taken or missing, bad token). Nothing was sent, so exiting
	// can't lose data; it makes a background feed fail visibly.
	Refused bool `json:"refused,omitempty"`
}

func runPush(c *client, stream string, tee bool, bufCap int, asJSON bool) int {
	p := &pusher{c: c, stream: stream, tee: tee, cap: bufCap, wake: make(chan struct{}, 1)}
	done := make(chan pushSummary)
	go func() { done <- p.send() }()
	go p.read(os.Stdin)
	sum := <-done // send returns after stdin ended, or at once if refused

	if sum.Sent == 0 && sum.Error == "" && sum.Unsent == 0 {
		sum.Error = "no valid JSON rows on stdin"
	}
	if asJSON {
		b, _ := json.Marshal(sum)
		fmt.Println(string(b))
	} else {
		target := stream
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
		if sum.Error != "" && p.fatal == nil { // fatal errors were printed when they happened
			fmt.Fprintln(os.Stderr, "error:", sum.Error)
		}
	}
	switch {
	case errors.As(p.fatal, new(*netErr)):
		return exitUnreachable
	case sum.Refused || sum.Error != "" || sum.Unsent > 0:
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
	obj, _, err := store.ParseLine(line)
	if err != nil {
		p.skipLocked(err)
		return
	}
	if obj == nil {
		return
	}
	p.buf = append(p.buf, obj)
	p.bufSize += len(obj)
	for len(p.buf) > p.cap || p.bufSize > maxBufBytes {
		if p.dropped == 0 {
			fmt.Fprintln(os.Stderr, "pipeshare: buffer full (server slow or unreachable); dropping oldest lines")
		}
		p.bufSize -= len(p.buf[0])
		p.buf = p.buf[1:]
		p.dropped++
	}
	if len(p.buf) >= batchLines {
		p.signal()
	}
}

func (p *pusher) queued() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.buf)
}

func (p *pusher) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// take removes the next batch, capped by lines and bytes.
func (p *pusher) take() (batch [][]byte, eof bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n, size := 0, 0
	for n < len(p.buf) && n < batchLines && (n == 0 || size+len(p.buf[n]) <= batchBytes) {
		size += len(p.buf[n]) + 1
		batch = append(batch, p.buf[n])
		n++
	}
	p.buf = p.buf[n:]
	p.bufSize -= size - n
	return batch, p.eof && len(p.buf) == 0
}

// send posts batches until stdin has ended and the buffer is empty. It posts
// an empty batch right away (claiming the stream, so a wrong id fails at
// once) and whenever nothing was sent for a minute (so the server knows the
// push is still running, however quiet the producer).
func (p *pusher) send() pushSummary {
	sum := pushSummary{Stream: p.stream}
	producer := randHex(6)
	n := 0
	var lastPost time.Time
	tick := time.NewTicker(flushEvery)
	defer tick.Stop()
	for {
		batch, last := p.take()
		if len(batch) > 0 && p.fatal == nil && p.pastDrain() {
			p.setFatal(fmt.Errorf("gave up sending %d s after input ended", int(drainTimeout.Seconds())))
		}
		if p.fatal != nil {
			sum.Unsent += len(batch) // keep draining stdin, discard
		} else if len(batch) > 0 || (!last && time.Since(lastPost) >= heartbeat) {
			if err := p.post(batch, fmt.Sprintf("%s:%d", producer, n), &sum); err != nil && n == 0 && errors.As(err, new(*apiErr)) {
				p.mu.Lock()
				p.fatal = err
				sum.Skipped, sum.Dropped, sum.Unsent = p.skipped, p.dropped, len(batch)+len(p.buf)
				p.mu.Unlock()
				sum.Error, sum.Refused = err.Error(), true
				fmt.Fprintf(os.Stderr, "pipeshare: error: %v\npipeshare: push refused before anything was sent; exiting\n", err)
				return sum
			} else if err != nil {
				p.setFatal(err)
				sum.Unsent += len(batch)
			} else {
				n++
				lastPost = time.Now()
			}
		}
		if last {
			if p.fatal == nil && sum.Sent > 0 {
				// tell the server this push is over, so its stream can become an orphan now
				p.post(nil, fmt.Sprintf("%s:%d", producer, n), &sum, "Pipeshare-End", "1")
			}
			break
		}
		// Wait for more input only when nothing is queued. (Waiting after every
		// short batch made a big backlog drain at 2 batches/s, so pushes gave up
		// at the drain deadline with rows still queued.)
		if p.queued() == 0 {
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
func (p *pusher) post(batch [][]byte, key string, sum *pushSummary, hdr ...string) error {
	body := bytes.Join(batch, []byte{'\n'})
	delay := 500 * time.Millisecond
	warned := false
	for {
		var resp struct {
			URL string `json:"url"`
		}
		h := map[string]string{"Pipeshare-Batch": key, "Content-Type": "application/x-ndjson"}
		for i := 0; i+1 < len(hdr); i += 2 {
			h[hdr[i]] = hdr[i+1]
		}
		err := p.c.do("POST", "/api/streams/"+p.stream, body, h, &resp)
		if err == nil {
			sum.Sent += len(batch)
			sum.URL = p.c.url(resp.URL)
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
