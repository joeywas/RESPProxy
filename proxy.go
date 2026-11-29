package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type config struct {
	listenAddress                   string
	seeds                           []string
	redisUsername                   string
	redisPassword                   string
	redisTLS                        bool
	redisTimeout                    time.Duration
	proxyUsername                   string
	proxyPassword                   string
	maxClients                      int
	clientIdleTimeout               time.Duration
	maxBackendConnectionsPerSession int
	debug                           bool
}

const (
	defaultMaxClients                      = 1000
	defaultClientIdleTimeout               = 5 * time.Minute
	defaultMaxBackendConnectionsPerSession = 16
)

type proxy struct {
	config config

	mu        sync.RWMutex
	slots     [16384]string
	nodes     []string
	rr        atomic.Uint64
	clientsMu sync.Mutex
	clients   map[net.Conn]struct{}
	clientsWG sync.WaitGroup
}

type backendConn struct {
	conn     net.Conn
	reader   *bufio.Reader
	writer   *bufio.Writer
	lastUsed time.Time
}

type clientSession struct {
	reader        *bufio.Reader
	backends      map[string]*backendConn
	authenticated bool
	clientName    string
	clientNameSet bool
}

func loadConfig() (config, error) {
	cfg := config{
		listenAddress:                   envOr("LISTEN_ADDR", "127.0.0.1:6379"),
		redisUsername:                   os.Getenv("REDIS_USERNAME"),
		redisPassword:                   os.Getenv("REDIS_PASSWORD"),
		proxyUsername:                   os.Getenv("PROXY_USERNAME"),
		proxyPassword:                   os.Getenv("PROXY_PASSWORD"),
		redisTimeout:                    5 * time.Second,
		maxClients:                      defaultMaxClients,
		clientIdleTimeout:               defaultClientIdleTimeout,
		maxBackendConnectionsPerSession: defaultMaxBackendConnectionsPerSession,
	}
	if raw := strings.TrimSpace(os.Getenv("REDIS_CLUSTER_NODES")); raw != "" {
		for _, seed := range strings.Split(raw, ",") {
			seed = strings.TrimSpace(seed)
			if seed != "" {
				cfg.seeds = append(cfg.seeds, seed)
			}
		}
	}
	if len(cfg.seeds) == 0 {
		return config{}, errors.New("REDIS_CLUSTER_NODES must contain at least one host:port seed")
	}
	for _, seed := range cfg.seeds {
		if _, _, err := net.SplitHostPort(seed); err != nil {
			return config{}, fmt.Errorf("invalid Redis seed %q: %w", seed, err)
		}
	}
	if cfg.redisUsername != "" && cfg.redisPassword == "" {
		return config{}, errors.New("REDIS_USERNAME requires REDIS_PASSWORD")
	}
	if cfg.proxyUsername != "" && cfg.proxyPassword == "" {
		return config{}, errors.New("PROXY_USERNAME requires PROXY_PASSWORD")
	}
	if raw := strings.TrimSpace(os.Getenv("REDIS_TLS")); raw != "" {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return config{}, fmt.Errorf("invalid REDIS_TLS value: %w", err)
		}
		cfg.redisTLS = enabled
	}
	if raw := strings.TrimSpace(os.Getenv("REDIS_TIMEOUT")); raw != "" {
		timeout, err := time.ParseDuration(raw)
		if err != nil || timeout <= 0 {
			return config{}, errors.New("REDIS_TIMEOUT must be a positive Go duration, such as 5s")
		}
		cfg.redisTimeout = timeout
	}
	if raw := strings.TrimSpace(os.Getenv("MAX_CLIENTS")); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit <= 0 {
			return config{}, errors.New("MAX_CLIENTS must be a positive integer")
		}
		cfg.maxClients = limit
	}
	if raw := strings.TrimSpace(os.Getenv("CLIENT_IDLE_TIMEOUT")); raw != "" {
		timeout, err := time.ParseDuration(raw)
		if err != nil || timeout <= 0 {
			return config{}, errors.New("CLIENT_IDLE_TIMEOUT must be a positive Go duration, such as 5m")
		}
		cfg.clientIdleTimeout = timeout
	}
	if raw := strings.TrimSpace(os.Getenv("MAX_BACKEND_CONNECTIONS_PER_SESSION")); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit <= 0 {
			return config{}, errors.New("MAX_BACKEND_CONNECTIONS_PER_SESSION must be a positive integer")
		}
		cfg.maxBackendConnectionsPerSession = limit
	}
	return cfg, nil
}

func envOr(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func (p *proxy) refreshTopology() error {
	var lastErr error
	for _, seed := range p.config.seeds {
		backend, err := p.dialBackend(seed)
		if err != nil {
			lastErr = err
			continue
		}
		reply, err := backend.execute([]string{"CLUSTER", "SLOTS"}, p.config.redisTimeout)
		backend.conn.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if reply.kind == '-' {
			lastErr = fmt.Errorf("CLUSTER SLOTS returned: %s", reply.bytes)
			continue
		}
		slots, nodes, err := parseClusterSlots(reply, seed)
		if err != nil {
			lastErr = err
			continue
		}
		p.mu.Lock()
		p.slots = slots
		p.nodes = nodes
		p.mu.Unlock()
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("no Redis cluster seeds were configured")
	}
	return fmt.Errorf("unable to load Redis Cluster topology: %w", lastErr)
}

func parseClusterSlots(reply *respValue, seed string) ([16384]string, []string, error) {
	var slots [16384]string
	if reply.kind != '*' || len(reply.items) == 0 {
		return slots, nil, errors.New("invalid CLUSTER SLOTS response")
	}
	seedHost, _, err := net.SplitHostPort(seed)
	if err != nil {
		return slots, nil, err
	}
	nodeSet := make(map[string]struct{})
	assigned := 0
	for _, slotRange := range reply.items {
		if len(slotRange.items) < 3 {
			return slots, nil, errors.New("invalid slot range in CLUSTER SLOTS response")
		}
		start, err := respInteger(slotRange.items[0])
		if err != nil {
			return slots, nil, err
		}
		end, err := respInteger(slotRange.items[1])
		if err != nil || start < 0 || end < start || end >= int64(len(slots)) {
			return slots, nil, errors.New("invalid slot boundaries in CLUSTER SLOTS response")
		}
		master := slotRange.items[2]
		if len(master.items) < 2 {
			return slots, nil, errors.New("invalid master address in CLUSTER SLOTS response")
		}
		host := string(master.items[0].bytes)
		if master.items[0].null || host == "" {
			host = seedHost
		}
		port, err := respInteger(master.items[1])
		if err != nil || port <= 0 || port > 65535 {
			return slots, nil, errors.New("invalid master port in CLUSTER SLOTS response")
		}
		address := net.JoinHostPort(host, strconv.FormatInt(port, 10))
		nodeSet[address] = struct{}{}
		for slot := start; slot <= end; slot++ {
			if slots[slot] != "" {
				return slots, nil, fmt.Errorf("overlapping slot assignment at slot %d", slot)
			}
			slots[slot] = address
			assigned++
		}
	}
	if assigned == 0 {
		return slots, nil, errors.New("Redis Cluster reported no assigned slots")
	}
	for slot, address := range slots {
		if address == "" {
			return slots, nil, fmt.Errorf("Redis Cluster reported no owner for slot %d", slot)
		}
	}
	nodes := make([]string, 0, len(nodeSet))
	for node := range nodeSet {
		nodes = append(nodes, node)
	}
	return slots, nodes, nil
}

func respInteger(value *respValue) (int64, error) {
	if value.kind == ':' {
		return value.num, nil
	}
	if value.kind == '$' || value.kind == '+' {
		number, err := strconv.ParseInt(string(value.bytes), 10, 64)
		if err == nil {
			return number, nil
		}
	}
	return 0, errors.New("expected an integer in CLUSTER SLOTS response")
}

func (p *proxy) dialBackend(address string) (*backendConn, error) {
	dialer := &net.Dialer{Timeout: p.config.redisTimeout}
	var conn net.Conn
	var err error
	if p.config.redisTLS {
		host, _, splitErr := net.SplitHostPort(address)
		if splitErr != nil {
			return nil, splitErr
		}
		conn, err = tls.DialWithDialer(dialer, "tcp", address, &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host})
	} else {
		conn, err = dialer.Dial("tcp", address)
	}
	if err != nil {
		return nil, err
	}
	backend := &backendConn{conn: conn, reader: bufio.NewReader(conn), writer: bufio.NewWriter(conn)}
	if p.config.redisPassword != "" {
		auth := []string{"AUTH", p.config.redisPassword}
		if p.config.redisUsername != "" {
			auth = []string{"AUTH", p.config.redisUsername, p.config.redisPassword}
		}
		reply, authErr := backend.execute(auth, p.config.redisTimeout)
		if authErr != nil || reply.kind != '+' {
			conn.Close()
			if authErr != nil {
				return nil, fmt.Errorf("backend authentication failed: %w", authErr)
			}
			return nil, fmt.Errorf("backend authentication rejected: %s", reply.bytes)
		}
	}
	return backend, nil
}

func (b *backendConn) execute(args []string, timeout time.Duration) (*respValue, error) {
	if err := b.conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	if err := writeCommand(b.writer, args); err != nil {
		return nil, err
	}
	if err := b.writer.Flush(); err != nil {
		return nil, err
	}
	reply, err := readRESP(b.reader, 0)
	if err != nil {
		return nil, err
	}
	if err := b.conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	return reply, nil
}

func (p *proxy) chooseNode(slot int, hasKey bool) (string, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if hasKey {
		address := p.slots[slot]
		if address == "" {
			return "", fmt.Errorf("Redis Cluster has no owner for slot %d", slot)
		}
		return address, nil
	}
	if len(p.nodes) == 0 {
		return "", errors.New("Redis Cluster topology is unavailable")
	}
	return p.nodes[p.rr.Add(1)%uint64(len(p.nodes))], nil
}

func (p *proxy) execute(session *clientSession, args []string, slot int, hasKey bool) ([]byte, error) {
	address, err := p.chooseNode(slot, hasKey)
	if err != nil {
		return nil, err
	}
	candidates := p.nodeCandidates(address)
	asking := false
	for redirects := 0; redirects <= 5; redirects++ {
		var lastErr error
		for _, candidate := range candidates {
			address = candidate
			backend, backendErr := session.backend(p, address)
			if backendErr != nil {
				lastErr = backendErr
				continue
			}
			if asking {
				ack, askErr := backend.execute([]string{"ASKING"}, p.config.redisTimeout)
				if askErr != nil {
					session.dropBackend(address)
					lastErr = askErr
					continue
				}
				if ack.kind == '-' {
					return ack.raw, nil
				}
			}
			reply, executeErr := backend.execute(args, p.config.redisTimeout)
			if executeErr != nil {
				session.dropBackend(address)
				lastErr = executeErr
				continue
			}
			if reply.kind != '-' {
				return reply.raw, nil
			}
			redirectSlot, redirectAddress, redirectErr := parseRedirectSlot(reply.bytes)
			if redirectErr != nil {
				return reply.raw, nil
			}
			if strings.HasPrefix(string(reply.bytes), "MOVED ") {
				_ = p.refreshTopology()
				p.setSlot(redirectSlot, redirectAddress)
				candidates = p.nodeCandidates(redirectAddress)
				asking = false
			} else {
				candidates = []string{redirectAddress}
				asking = true
			}
			lastErr = nil
			break
		}
		if lastErr != nil {
			return nil, lastErr
		}
		if asking || (redirects < 5 && len(candidates) > 0) {
			continue
		}
	}
	return nil, errors.New("too many Redis Cluster redirections")
}

func (p *proxy) nodeCandidates(address string) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	candidates := make([]string, 0, len(p.nodes)+1)
	seen := make(map[string]struct{})
	if address != "" {
		candidates = append(candidates, address)
		seen[address] = struct{}{}
	}
	for _, node := range p.nodes {
		if _, exists := seen[node]; exists {
			continue
		}
		candidates = append(candidates, node)
		seen[node] = struct{}{}
	}
	return candidates
}

func (p *proxy) setSlot(slot int, address string) {
	if slot < 0 || slot >= len(p.slots) {
		return
	}
	p.mu.Lock()
	p.slots[slot] = address
	found := false
	for _, node := range p.nodes {
		if node == address {
			found = true
			break
		}
	}
	if !found {
		p.nodes = append(p.nodes, address)
	}
	p.mu.Unlock()
}

func parseRedirect(message []byte) (string, error) {
	fields := strings.Fields(string(message))
	if len(fields) != 3 || (fields[0] != "MOVED" && fields[0] != "ASK") {
		return "", errors.New("not a Redis Cluster redirection")
	}
	if _, _, err := net.SplitHostPort(fields[2]); err != nil {
		return "", fmt.Errorf("invalid redirect address: %w", err)
	}
	return fields[2], nil
}

func parseRedirectSlot(message []byte) (int, string, error) {
	fields := strings.Fields(string(message))
	if len(fields) != 3 || (fields[0] != "MOVED" && fields[0] != "ASK") {
		return 0, "", errors.New("not a Redis Cluster redirection")
	}
	redirectAddress := fields[2]
	if _, _, err := net.SplitHostPort(redirectAddress); err != nil {
		return 0, "", fmt.Errorf("invalid redirect address: %w", err)
	}
	redirectSlot, err := strconv.Atoi(fields[1])
	if err != nil || redirectSlot < 0 || redirectSlot >= 16384 {
		return 0, "", errors.New("invalid redirection slot")
	}
	if fields[0] == "ASK" {
		return redirectSlot, redirectAddress, nil
	}
	return redirectSlot, redirectAddress, nil
}

func (s *clientSession) backend(p *proxy, address string) (*backendConn, error) {
	if backend := s.backends[address]; backend != nil {
		backend.lastUsed = time.Now()
		return backend, nil
	}
	if p.config.maxBackendConnectionsPerSession <= 0 {
		return nil, errors.New("backend connection limit must be positive")
	}
	if len(s.backends) >= p.config.maxBackendConnectionsPerSession {
		s.evictLeastRecentlyUsedBackend()
	}
	backend, err := p.dialBackend(address)
	if err != nil {
		return nil, err
	}
	backend.lastUsed = time.Now()
	s.backends[address] = backend
	return backend, nil
}

func (s *clientSession) evictLeastRecentlyUsedBackend() {
	oldestAddress := ""
	var oldestTime time.Time
	for address, backend := range s.backends {
		if oldestAddress == "" || backend.lastUsed.Before(oldestTime) {
			oldestAddress = address
			oldestTime = backend.lastUsed
		}
	}
	if oldestAddress != "" {
		s.dropBackend(oldestAddress)
	}
}

func (s *clientSession) dropBackend(address string) {
	if backend := s.backends[address]; backend != nil {
		backend.conn.Close()
		delete(s.backends, address)
	}
}

func (p *proxy) serveClient(conn net.Conn) {
	defer conn.Close()
	defer p.removeClient(conn)
	defer p.clientsWG.Done()
	session := &clientSession{
		reader:        bufio.NewReader(conn),
		backends:      make(map[string]*backendConn),
		authenticated: p.config.proxyPassword == "",
	}
	defer func() {
		for _, backend := range session.backends {
			backend.conn.Close()
		}
	}()

	for {
		if err := conn.SetReadDeadline(time.Now().Add(p.config.clientIdleTimeout)); err != nil {
			return
		}
		args, err := readCommand(session.reader)
		if err != nil {
			if !errors.Is(err, io.EOF) && !isClientDisconnect(err) {
				log.Printf("client protocol error: %v", err)
			}
			return
		}
		started := time.Now()
		reply, closeClient, handled := p.localCommand(session, args)
		if handled {
			if err := writeClientReply(conn, reply, p.config.clientIdleTimeout); err != nil || closeClient {
				return
			}
			if p.config.debug && isSuccessfulReply(reply) {
				if err := writeDebugOperation(os.Stdout, strings.ToUpper(args[0]), started); err != nil {
					log.Printf("debug console output failed: %v", err)
				}
			}
			continue
		}
		if !session.authenticated {
			if err := writeClientReply(conn, []byte("-NOAUTH Authentication required.\r\n"), p.config.clientIdleTimeout); err != nil {
				return
			}
			continue
		}
		slot, hasKey, err := commandSlot(args)
		if err != nil {
			if writeErr := writeClientReply(conn, errorReply(err.Error()), p.config.clientIdleTimeout); writeErr != nil {
				return
			}
			continue
		}
		reply, err = p.execute(session, args, slot, hasKey)
		if err != nil {
			reply = errorReply("backend error: " + err.Error())
		}
		if p.config.debug && isSuccessfulReply(reply) {
			if err := writeDebugOperation(os.Stdout, strings.ToUpper(args[0]), started); err != nil {
				log.Printf("debug console output failed: %v", err)
			}
		}
		if err := writeClientReply(conn, reply, p.config.clientIdleTimeout); err != nil {
			return
		}
	}
}

func writeClientReply(conn net.Conn, reply []byte, timeout time.Duration) error {
	if timeout > 0 {
		if err := conn.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
			return err
		}
		defer conn.SetWriteDeadline(time.Time{})
	}
	return writeAll(conn, reply)
}

func isSuccessfulReply(reply []byte) bool {
	return len(reply) > 0 && reply[0] != '-'
}

func writeDebugOperation(w io.Writer, command string, started time.Time) error {
	_, err := fmt.Fprintf(w, "DEBUG command=%s result=success duration=%s\n", command, time.Since(started).Round(time.Microsecond))
	return err
}

func isClientDisconnect(err error) bool {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "read" {
		return true
	}
	return errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE)
}

func (p *proxy) localCommand(session *clientSession, args []string) ([]byte, bool, bool) {
	command := strings.ToUpper(args[0])
	if !session.authenticated && command != "AUTH" && command != "QUIT" {
		return []byte("-NOAUTH Authentication required.\r\n"), false, true
	}
	switch command {
	case "AUTH":
		if len(args) != 2 && len(args) != 3 {
			return errorReply("wrong number of arguments for 'auth' command"), false, true
		}
		if p.config.proxyPassword == "" {
			session.authenticated = true
			return []byte("+OK\r\n"), false, true
		}
		var username, password string
		if len(args) == 2 {
			username, password = "default", args[1]
		} else if len(args) == 3 {
			username, password = args[1], args[2]
		}
		expectedUsername := p.config.proxyUsername
		if expectedUsername == "" {
			expectedUsername = "default"
		}
		usernameHash := sha256.Sum256([]byte(username))
		expectedUsernameHash := sha256.Sum256([]byte(expectedUsername))
		passwordHash := sha256.Sum256([]byte(password))
		expectedPasswordHash := sha256.Sum256([]byte(p.config.proxyPassword))
		if subtle.ConstantTimeCompare(usernameHash[:], expectedUsernameHash[:]) == 1 &&
			subtle.ConstantTimeCompare(passwordHash[:], expectedPasswordHash[:]) == 1 {
			session.authenticated = true
			return []byte("+OK\r\n"), false, true
		}
		return []byte("-WRONGPASS invalid username-password pair\r\n"), false, true
	case "SELECT":
		if len(args) == 2 && args[1] == "0" {
			return []byte("+OK\r\n"), false, true
		}
		return errorReply("only database 0 is supported"), false, true
	case "QUIT":
		return []byte("+OK\r\n"), true, true
	case "CLIENT":
		if len(args) < 2 {
			return errorReply("wrong number of arguments for 'client' command"), false, true
		}
		switch strings.ToUpper(args[1]) {
		case "SETINFO":
			if len(args) == 4 && (strings.EqualFold(args[2], "LIB-NAME") || strings.EqualFold(args[2], "LIB-VER")) {
				return []byte("+OK\r\n"), false, true
			}
			return errorReply("unsupported CLIENT SETINFO subcommand"), false, true
		case "SETNAME":
			if len(args) == 3 {
				session.clientName = args[2]
				session.clientNameSet = true
				return []byte("+OK\r\n"), false, true
			}
			return errorReply("wrong number of arguments for 'client setname' command"), false, true
		case "GETNAME":
			if len(args) != 2 {
				return errorReply("wrong number of arguments for 'client getname' command"), false, true
			}
			if !session.clientNameSet {
				return []byte("$-1\r\n"), false, true
			}
			return []byte(fmt.Sprintf("$%d\r\n%s\r\n", len(session.clientName), session.clientName)), false, true
		default:
			return errorReply("unsupported CLIENT subcommand"), false, true
		}
	default:
		return nil, false, false
	}
}

func (p *proxy) listenAndServe(ctx context.Context, ready chan<- error) error {
	listener, err := net.Listen("tcp", p.config.listenAddress)
	if err != nil {
		reportReady(ready, err)
		return err
	}
	reportReady(ready, nil)
	done := make(chan struct{})
	defer close(done)
	defer listener.Close()
	defer func() {
		p.closeClients()
		p.clientsWG.Wait()
	}()
	go func() {
		select {
		case <-ctx.Done():
			_ = listener.Close()
		case <-done:
		}
	}()
	log.Printf("RESP2 proxy listening on %s", p.config.listenAddress)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			return err
		}
		if !p.addClient(conn) {
			_ = conn.Close()
			continue
		}
		go p.serveClient(conn)
	}
	return nil
}

func (p *proxy) addClient(conn net.Conn) bool {
	p.clientsMu.Lock()
	defer p.clientsMu.Unlock()
	if p.config.maxClients <= 0 || len(p.clients) >= p.config.maxClients {
		return false
	}
	p.clients[conn] = struct{}{}
	p.clientsWG.Add(1)
	return true
}

func (p *proxy) removeClient(conn net.Conn) {
	p.clientsMu.Lock()
	delete(p.clients, conn)
	p.clientsMu.Unlock()
}

func (p *proxy) closeClients() {
	p.clientsMu.Lock()
	defer p.clientsMu.Unlock()
	for conn := range p.clients {
		_ = conn.Close()
	}
}
