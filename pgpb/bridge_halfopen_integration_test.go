package pgpb

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestBridge_DetectsHalfOpenListenConnection puts the LISTEN connection
// behind a proxy that silently stops forwarding it, as a dead network path
// does: no error and no FIN reach either side. The ping after a silent
// interval must notice it, and the loop must listen again on a new
// connection within the ping interval plus the ping timeout.
func TestBridge_DetectsHalfOpenListenConnection(t *testing.T) {
	pgURL := getTestPostgresURL(t)
	dbName := "pgpb_listen_halfopen_" + randomSuffix()
	db := openTestDB(t, pgURL, dbName)
	defer func() {
		db.Close()
		dropTestDB(t, pgURL, dbName)
	}()

	u := mustParseConnURL(pgURL)
	u.Path = "/" + dbName
	proxy := newBlackholeProxy(t, u.Host)
	defer proxy.close()
	u.Host = proxy.addr()

	const pingInterval = 100 * time.Millisecond
	bridge := &RealtimeBridge{
		channelID:      genChannelID(),
		db:             db,
		connURL:        u.String(),
		pingInterval:   pingInterval,
		reconnectDelay: 50 * time.Millisecond,
	}

	ctx, cancel := contextWithTimeout(30 * time.Second)
	defer cancel()

	relistens := make(chan string, 10)
	bridge.onRelisten = func(ch string) { relistens <- ch }
	got := make(chan string, 10)
	ready := make(chan struct{})
	go bridge.listenLoop(ctx, "halfopen_test", func() { close(ready) }, func(n *pgconnNotification) { got <- n.Payload })
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("first LISTEN never completed")
	}

	// every connection open now goes silent; new ones are forwarded
	proxy.blackholeExisting()
	start := time.Now()

	limit := pingInterval + listenPingTimeout + 2*time.Second
	select {
	case <-relistens:
		t.Logf("listening again after %s", time.Since(start).Round(time.Millisecond))
	case <-time.After(limit):
		t.Fatalf("half-open LISTEN connection not replaced within %s", limit)
	}

	if _, err := db.Exec(`SELECT pg_notify('halfopen_test', 'after-reconnect')`); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-got:
		if p != "after-reconnect" {
			t.Fatalf("payload %q", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no notification on the new connection")
	}
}

// blackholeProxy forwards TCP connections to target. blackholeExisting
// makes every connection open at that moment drop all further traffic in
// both directions while staying open.
type blackholeProxy struct {
	t        *testing.T
	target   string
	listener net.Listener

	mu    sync.Mutex
	pairs []*proxiedPair
	wg    sync.WaitGroup
}

type proxiedPair struct {
	client, server net.Conn
	dead           atomic.Bool
}

func newBlackholeProxy(t *testing.T, target string) *blackholeProxy {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &blackholeProxy{t: t, target: target, listener: l}
	p.wg.Add(1)
	go p.accept()
	return p
}

func (p *blackholeProxy) addr() string { return p.listener.Addr().String() }

func (p *blackholeProxy) accept() {
	defer p.wg.Done()
	for {
		client, err := p.listener.Accept()
		if err != nil {
			return
		}
		server, err := net.Dial("tcp", p.target)
		if err != nil {
			client.Close()
			continue
		}
		pair := &proxiedPair{client: client, server: server}
		p.mu.Lock()
		p.pairs = append(p.pairs, pair)
		p.mu.Unlock()
		p.wg.Add(2)
		go p.pipe(pair, client, server)
		go p.pipe(pair, server, client)
	}
}

// pipe copies src to dst until the pair is blackholed, then reads and
// discards src so nothing is forwarded and no error is reported.
func (p *blackholeProxy) pipe(pair *proxiedPair, src, dst net.Conn) {
	defer p.wg.Done()
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 && !pair.dead.Load() {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			if !pair.dead.Load() {
				dst.Close() // pass the close on, as a live path would
			}
			return
		}
	}
}

func (p *blackholeProxy) blackholeExisting() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pair := range p.pairs {
		pair.dead.Store(true)
	}
}

func (p *blackholeProxy) close() {
	p.listener.Close()
	p.mu.Lock()
	for _, pair := range p.pairs {
		pair.client.Close()
		pair.server.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
}
