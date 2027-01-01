package audit

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SyslogConfig points at a syslog server.
type SyslogConfig struct {
	Network string      // "tcp" or "tls"
	Address string      // host:port
	TLS     *tls.Config // for "tls"; nil verifies the server against the system roots

	Hostname string // empty means the machine's name
	AppName  string // empty means "tasch"

	QueueSize    int           // records held while the server is slow or away; 0 means 4096
	Timeout      time.Duration // to connect and to write one message; 0 means 10 s
	RetryBackoff time.Duration // first wait after a failure, doubled up to 30 s; 0 means 500 ms
}

// SyslogStats counts what a Syslog sink has done.
type SyslogStats struct {
	Sent    uint64 // handed to the network; syslog over TCP has no acknowledgement
	Dropped uint64 // discarded because the queue was full, or left over at Close
}

// Syslog is a Sink that sends RFC 5424 messages over TCP or TLS with the octet-counted framing of
// RFC 6587. It is written here because log/syslog does not exist on Windows.
//
// Delivery is not guaranteed. Syslog has no acknowledgement, so messages in flight when a
// connection breaks are lost, and a full queue drops new ones. The file is the record; a receiver
// sees what it missed as gaps in the sequence numbers.
type Syslog struct {
	cfg    SyslogConfig
	header string // " HOSTNAME APP-NAME PROCID "

	queue   chan Message
	closing chan struct{} // closed by Close: send what is queued, then stop
	done    chan struct{}
	abort   context.CancelFunc // stops without sending the rest

	mu     sync.Mutex
	closed bool
	stats  SyslogStats
}

// NewSyslog starts a sink. It does not wait for the server to be reachable.
func NewSyslog(cfg SyslogConfig) (*Syslog, error) {
	if cfg.Network != "tcp" && cfg.Network != "tls" {
		return nil, fmt.Errorf("syslog: network %q: want tcp or tls", cfg.Network)
	}
	host, _, err := net.SplitHostPort(cfg.Address)
	if err != nil {
		return nil, fmt.Errorf("syslog: address %q: %w", cfg.Address, err)
	}
	if cfg.Network == "tls" {
		t := cfg.TLS.Clone()
		if t == nil {
			t = &tls.Config{}
		}
		t.MinVersion = max(t.MinVersion, tls.VersionTLS12)
		if t.ServerName == "" {
			t.ServerName = host
		}
		cfg.TLS = t
	}
	if cfg.Hostname == "" {
		cfg.Hostname, _ = os.Hostname()
	}
	if cfg.AppName == "" {
		cfg.AppName = "tasch"
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 4096
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.RetryBackoff <= 0 {
		cfg.RetryBackoff = 500 * time.Millisecond
	}
	ctx, abort := context.WithCancel(context.Background())
	s := &Syslog{
		cfg:     cfg,
		header:  " " + headerField(cfg.Hostname, 255) + " " + headerField(cfg.AppName, 48) + " " + strconv.Itoa(os.Getpid()) + " ",
		queue:   make(chan Message, cfg.QueueSize),
		closing: make(chan struct{}),
		done:    make(chan struct{}),
		abort:   abort,
	}
	go s.run(ctx)
	return s, nil
}

// headerField keeps to the printable ASCII without spaces that RFC 5424 allows in a header.
func headerField(v string, n int) string {
	v = strings.Map(func(r rune) rune {
		if r < 33 || r > 126 {
			return '_'
		}
		return r
	}, v)
	if v == "" {
		return "-"
	}
	return v[:min(len(v), n)]
}

// format builds one framed message: "LEN <PRI>1 TIME HOST APP PID MSGID - JSON".
func (s *Syslog) format(m Message) []byte {
	const facility = 13 // log audit
	severity, msgid := 6, "audit"
	if r := m.Entry.Result; r == ResultDenied || r == ResultFailed {
		severity = 4
	}
	if m.Anchor {
		msgid = "anchor"
	}
	msg := fmt.Appendf(nil, "<%d>1 %s%s%s - %s", facility*8+severity,
		m.Entry.Time.UTC().Format("2006-01-02T15:04:05.000000Z"), s.header, msgid, m.Line)
	return append(strconv.AppendInt(nil, int64(len(msg)), 10), append([]byte{' '}, msg...)...)
}

// Send queues a message, dropping it if the queue is full.
func (s *Syslog) Send(m Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		select {
		case s.queue <- m:
			return
		default:
		}
	}
	s.stats.Dropped++
}

// Stats returns the counters.
func (s *Syslog) Stats() SyslogStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

// Close sends what is queued until ctx ends.
func (s *Syslog) Close(ctx context.Context) error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.closing)
	}
	s.mu.Unlock()
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
	}
	s.abort()
	<-s.done
	return fmt.Errorf("syslog %s: messages were not sent: %w", s.cfg.Address, ctx.Err())
}

func (s *Syslog) run(ctx context.Context) {
	var conn net.Conn
	var stop func() bool
	disconnect := func() {
		if conn != nil {
			stop()
			_ = conn.Close()
			conn = nil
		}
	}
	defer func() {
		disconnect()
		s.mu.Lock()
		s.stats.Dropped += uint64(len(s.queue))
		s.mu.Unlock()
		close(s.done)
	}()

	for ctx.Err() == nil {
		var m Message
		select {
		case m = <-s.queue:
		case <-ctx.Done():
			return
		case <-s.closing:
			// Nothing more is queued once closing, so an empty queue stays empty.
			select {
			case m = <-s.queue:
			default:
				return
			}
		}
		frame := s.format(m)
		for wait := s.cfg.RetryBackoff; ; wait = min(wait*2, 30*time.Second) {
			var err error
			if conn == nil {
				if conn, err = s.dial(ctx); err == nil {
					c := conn
					// Aborting has to interrupt a write that is blocked.
					stop = context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Unix(1, 0)) })
					// The server sends nothing, so a read ends when it closes the
					// connection; without this the next writes would seem to succeed.
					go func() {
						_, _ = io.Copy(io.Discard, c)
						_ = c.Close()
					}()
				}
			}
			if err == nil {
				err = conn.SetWriteDeadline(time.Now().Add(s.cfg.Timeout))
			}
			if err == nil && ctx.Err() == nil {
				_, err = conn.Write(frame)
			}
			if err == nil && ctx.Err() == nil {
				break
			}
			disconnect()
			select {
			case <-ctx.Done():
				s.mu.Lock()
				s.stats.Dropped++ // the one in hand
				s.mu.Unlock()
				return
			case <-time.After(wait):
			}
		}
		s.mu.Lock()
		s.stats.Sent++
		s.mu.Unlock()
	}
}

func (s *Syslog) dial(ctx context.Context) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	if s.cfg.Network == "tls" {
		// The handshake is part of dialling, so it is under the same timeout.
		return (&tls.Dialer{Config: s.cfg.TLS}).DialContext(ctx, "tcp", s.cfg.Address)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", s.cfg.Address)
}
