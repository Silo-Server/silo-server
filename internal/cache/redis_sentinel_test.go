package cache

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
)

// respTestServer speaks enough RESP2 for a go-redis client to connect,
// authenticate, select a database and run a few commands. It records every
// command it receives, and each SUBSCRIBE and PUBLISH with the database its
// connection had selected. reply answers the commands only one kind of
// server knows.
type respTestServer struct {
	addr  string
	reply func(args []string) (string, bool)
	// stop closes the listener and every connection, as a server does that
	// went away. It also runs when the test ends.
	stop func()

	mu       sync.Mutex
	stopped  bool
	conns    []net.Conn
	commands []string
	// perConn holds the same commands, one slice per connection.
	perConn [][]string
	// scoped holds each SUBSCRIBE and PUBLISH with its connection's database.
	scoped []string
	// ended counts the connections that have closed.
	ended int
}

// startRESPTestServer listens on a loopback port, with TLS when serverTLS is
// set.
func startRESPTestServer(t *testing.T, serverTLS *tls.Config, reply func(args []string) (string, bool)) *respTestServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &respTestServer{addr: ln.Addr().String(), reply: reply}
	if serverTLS != nil {
		ln = tls.NewListener(ln, serverTLS)
	}
	var wg sync.WaitGroup
	s.stop = sync.OnceFunc(func() {
		s.mu.Lock()
		s.stopped = true
		for _, conn := range s.conns {
			_ = conn.Close()
		}
		s.mu.Unlock()
		_ = ln.Close()
		wg.Wait()
	})
	t.Cleanup(s.stop)
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			if s.stopped {
				s.mu.Unlock()
				_ = conn.Close()
				continue
			}
			s.conns = append(s.conns, conn)
			s.mu.Unlock()
			wg.Go(func() { s.serve(conn) })
		}
	})
	return s
}

func (s *respTestServer) serve(conn net.Conn) {
	r := bufio.NewReader(conn)
	s.mu.Lock()
	id := len(s.perConn)
	s.perConn = append(s.perConn, nil)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.ended++
		s.mu.Unlock()
	}()
	db := "0"
	for {
		args, err := readRESPTestCommand(r)
		if err != nil || len(args) == 0 {
			return
		}
		// go-redis sends command names in lower case.
		args[0] = strings.ToUpper(args[0])
		s.mu.Lock()
		s.commands = append(s.commands, strings.Join(args, " "))
		s.perConn[id] = append(s.perConn[id], strings.Join(args, " "))
		switch {
		case args[0] == "SELECT" && len(args) == 2:
			db = args[1]
		case (args[0] == "SUBSCRIBE" || args[0] == "PUBLISH") && len(args) >= 2:
			s.scoped = append(s.scoped, fmt.Sprintf("%s %s on database %s", args[0], args[1], db))
		}
		s.mu.Unlock()

		// HELLO and CLIENT SETINFO: a Redis error keeps go-redis on RESP2.
		reply := "-ERR unknown command\r\n"
		if custom, ok := s.reply(args); ok {
			reply = custom
		} else {
			switch args[0] {
			case "AUTH", "SELECT", "SET":
				reply = "+OK\r\n"
			case "PUBLISH":
				reply = ":0\r\n"
			case "SUBSCRIBE":
				var b strings.Builder
				for i, channel := range args[1:] {
					fmt.Fprintf(&b, "*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(channel), channel, i+1)
				}
				reply = b.String()
			}
		}
		if _, err := io.WriteString(conn, reply); err != nil {
			return
		}
	}
}

func (s *respTestServer) received() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.commands)
}

// pubsub returns each SUBSCRIBE and PUBLISH the server received, with the
// database its connection had selected.
func (s *respTestServer) pubsub() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.scoped)
}

// count returns how many times the server received command.
func (s *respTestServer) count(command string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, got := range s.commands {
		if got == command {
			n++
		}
	}
	return n
}

func readRESPTestCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("unexpected RESP line %q", line)
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, n)
	for range n {
		header, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(header, "$")))
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:size]))
	}
	return args, nil
}

// respTestRedis answers only the commands every respTestServer knows.
func respTestRedis([]string) (string, bool) { return "", false }

// respTestSentinel answers as a Sentinel that names the server at addr as the
// master.
func respTestSentinel(t *testing.T, addr string) func(args []string) (string, bool) {
	t.Helper()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	return func(args []string) (string, bool) {
		if len(args) < 2 || args[0] != "SENTINEL" {
			return "", false
		}
		switch strings.ToLower(args[1]) {
		case "get-master-addr-by-name":
			return fmt.Sprintf("*2\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(host), host, len(port), port), true
		case "sentinels":
			return "*0\r\n", true
		}
		return "", false
	}
}

// main logs the error a subscription returns, and go-redis quotes the dial
// address in it, so a URL that does not parse must not become the address.
func TestEventBusErrorDoesNotQuoteAnInvalidURL(t *testing.T) {
	bus := NewEventBus(config.RedisConfig{URL: "redis://watcher:sentinel-secret@127.0.0.1:26379?master_name=mymaster&password=redis-secret&route_randomly=true"})
	t.Cleanup(func() { _ = bus.Close() })
	err := bus.Subscribe(t.Context(), ChannelAdmin, func(Event) {})
	if err == nil {
		t.Fatal("subscribing with an invalid URL succeeded")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("the error quotes a password: %v", err)
	}
	if !strings.Contains(err.Error(), "route_randomly") {
		t.Fatalf("err = %v, want the reason the URL was rejected", err)
	}
}

// respTestPong is the reply Redis gives a PING on a subscribed connection.
const respTestPong = "*2\r\n$4\r\npong\r\n$0\r\n\r\n"

// respTestMessage is a published event as a subscriber receives it.
func respTestMessage(t *testing.T, channel string, event Event) string {
	t.Helper()
	payload, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("*3\r\n$7\r\nmessage\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(channel), channel, len(payload), payload)
}

// respTestSilent takes pings and never answers, as a server does that froze
// or dropped off the network without closing its connections.
func respTestSilent(args []string) (string, bool) {
	return "", args[0] == "PING"
}

// respTestPublishing answers pings, and publishes event to every connection
// that subscribes.
func respTestPublishing(t *testing.T, event Event) func(args []string) (string, bool) {
	t.Helper()
	return func(args []string) (string, bool) {
		switch args[0] {
		case "PING":
			return respTestPong, true
		case "SUBSCRIBE":
			return fmt.Sprintf("*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:1\r\n", len(args[1]), args[1]) +
				respTestMessage(t, args[1], event), true
		}
		return "", false
	}
}

// sentinelTestBus returns an event bus with intervals short enough for a
// test, and the fake Sentinel it asks. The Sentinel names the server master
// points at and takes lookupDelay to do so.
func sentinelTestBus(t *testing.T, master *atomic.Pointer[respTestServer], silenceLimit, lookupDelay time.Duration) (*RedisEventBus, *respTestServer) {
	t.Helper()
	sentinel := startRESPTestServer(t, nil, func(args []string) (string, bool) {
		if len(args) > 1 && strings.EqualFold(args[1], "get-master-addr-by-name") {
			time.Sleep(lookupDelay)
		}
		return respTestSentinel(t, master.Load().addr)(args)
	})
	bus := newRedisEventBus(config.RedisConfig{URL: "redis://" + sentinel.addr + "?master_name=mymaster"})
	bus.pingInterval, bus.silenceLimit = 20*time.Millisecond, silenceLimit
	t.Cleanup(func() { _ = bus.Close() })
	return bus, sentinel
}

// Runs without Redis. The first master accepts the subscription and then
// answers nothing, as a server does that froze or dropped off the network
// without closing its connections. Sentinel then names a second master. The
// bus has to notice the silence, ask Sentinel again and subscribe there.
func TestEventBusLeavesAMasterThatStoppedAnswering(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	silent := startRESPTestServer(t, nil, respTestSilent)
	want := Event{Type: EventSettingsChanged, Payload: "from the new master"}
	promoted := startRESPTestServer(t, nil, respTestPublishing(t, want))
	var master atomic.Pointer[respTestServer]
	master.Store(silent)
	bus, _ := sentinelTestBus(t, &master, time.Second, 0)
	// Subscribe two handlers on ChannelAdmin so Sentinel failover also proves
	// every handler attached to a shared channel receives events from the new master.
	eventsA := make(chan Event, 64)
	eventsB := make(chan Event, 64)
	// Callers subscribe with contexts that end long before the bus is closed,
	// and the subscription has to reconnect after that too.
	callerCtx, callerDone := context.WithCancel(ctx)
	err := bus.Subscribe(callerCtx, ChannelAdmin, func(event Event) { eventsA <- event })
	if err == nil {
		err = bus.Subscribe(callerCtx, ChannelAdmin, func(event Event) { eventsB <- event })
	}
	callerDone()
	if err != nil {
		t.Fatalf("subscribe through Sentinel: %v", err)
	}
	if got := silent.count("SUBSCRIBE " + ChannelAdmin); got != 1 {
		t.Fatalf("the first master received %d SUBSCRIBE commands for %s, want 1", got, ChannelAdmin)
	}

	master.Store(promoted)
	for name, ch := range map[string]chan Event{"first": eventsA, "second": eventsB} {
		select {
		case got := <-ch:
			if got != want {
				t.Fatalf("%s handler received %+v, want the event the new master published", name, got)
			}
		case <-ctx.Done():
			t.Fatalf("%s handler stayed on the silent master; the new master received %q", name, promoted.received())
		}
	}
}
