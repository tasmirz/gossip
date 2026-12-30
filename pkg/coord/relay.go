package coord

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	wsMagicGUID           = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	defaultACPAckTimeoutS = 60
	defaultEscalationTick = 5 * time.Second
)

// RelayMessage is a persisted local loopback message between coding agents.
type RelayMessage struct {
	Record string         `json:"_record,omitempty"`
	ID     string         `json:"id"`
	Seq    int64          `json:"seq"`
	TS     string         `json:"ts"`
	From   string         `json:"from"`
	To     string         `json:"to"`
	Kind   string         `json:"kind"`
	Body   string         `json:"body"`
	Meta   map[string]any `json:"meta,omitempty"`
}

type relayAckRecord struct {
	Record string   `json:"_record"`
	TS     string   `json:"ts"`
	Agent  string   `json:"agent"`
	IDs    []string `json:"ids"`
}

// RelayEscalation tracks an unacknowledged message waiting for ACK or ACP escalation.
type RelayEscalation struct {
	MessageID  string `json:"message_id"`
	From       string `json:"from"`
	To         string `json:"to"`
	Kind       string `json:"kind"`
	Preview    string `json:"preview"`
	CreatedAt  int64  `json:"created_at"`
	DeadlineAt int64  `json:"deadline_at"`
	TimeoutS   int    `json:"timeout_s"`
	Escalated  bool   `json:"escalated,omitempty"`
	Result     string `json:"result,omitempty"`
}

// RelayBrief is a compact low-token status snapshot for an agent.
type RelayBrief struct {
	Agent              string           `json:"agent"`
	Unread             int              `json:"unread"`
	UnreadHeaders      []map[string]any `json:"unread_headers"`
	WSOnline           []string         `json:"ws_online"`
	PendingEscalations int              `json:"pending_escalations"`
}

type wsClient struct {
	agent string
	conn  net.Conn
	bw    *bufio.Writer
	mu    sync.Mutex
	dead  bool
}

func (c *wsClient) sendJSON(v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.writeFrame(0x1, payload)
}

func (c *wsClient) writeFrame(opcode byte, payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dead {
		return errors.New("websocket closed")
	}
	header := []byte{0x80 | opcode}
	n := len(payload)
	switch {
	case n < 126:
		header = append(header, byte(n))
	case n <= 65535:
		header = append(header, 126, byte(n>>8), byte(n))
	default:
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(n))
		header = append(header, 127)
		header = append(header, lenBuf[:]...)
	}
	if _, err := c.bw.Write(header); err != nil {
		c.dead = true
		return err
	}
	if n > 0 {
		if _, err := c.bw.Write(payload); err != nil {
			c.dead = true
			return err
		}
	}
	if err := c.bw.Flush(); err != nil {
		c.dead = true
		return err
	}
	return nil
}

func (c *wsClient) close() {
	c.mu.Lock()
	if c.dead {
		c.mu.Unlock()
		return
	}
	c.dead = true
	c.mu.Unlock()
	_ = c.conn.Close()
}

// LocalRelay provides a zero-friction loopback-only HTTP + RFC 6455 WebSocket
// message relay with instant push wakeup and 60s ACK-or-ACP escalation.
type LocalRelay struct {
	storePath  string
	mu         sync.Mutex
	messages   []RelayMessage
	readBy     map[string]map[string]bool
	wsClients  map[string]map[*wsClient]bool
	waiters    map[string][]chan struct{}
	pending    map[string]*RelayEscalation
	alerts     []RelayEscalation
	ackTimeout time.Duration
	acpArgv    []string
	acpCwd     string
	stopOnce   sync.Once
	stopCh     chan struct{}
}

// NewLocalRelay creates a persistent loopback relay backed by storePath.
// If storePath is empty, the relay runs purely in memory.
func NewLocalRelay(storePath string) *LocalRelay {
	r := &LocalRelay{
		storePath:  storePath,
		readBy:     map[string]map[string]bool{},
		wsClients:  map[string]map[*wsClient]bool{},
		waiters:    map[string][]chan struct{}{},
		pending:    map[string]*RelayEscalation{},
		ackTimeout: defaultACPAckTimeoutS * time.Second,
		stopCh:     make(chan struct{}),
	}
	if raw := strings.TrimSpace(os.Getenv("GOSSIP_RELAY_ACP_ARGV")); raw != "" {
		var argv []string
		if err := json.Unmarshal([]byte(raw), &argv); err == nil && len(argv) > 0 {
			r.acpArgv = argv
		}
	}
	if raw := strings.TrimSpace(os.Getenv("GOSSIP_RELAY_ACK_TIMEOUT_S")); raw != "" {
		if secs, err := strconv.Atoi(raw); err == nil && secs > 0 && secs <= 3600 {
			r.ackTimeout = time.Duration(secs) * time.Second
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		r.acpCwd = cwd
	}
	r.load()
	go r.escalationLoop()
	return r
}

// Close stops the background escalation loop and closes open WebSocket clients.
func (r *LocalRelay) Close() {
	r.stopOnce.Do(func() {
		close(r.stopCh)
		r.mu.Lock()
		var clients []*wsClient
		for _, set := range r.wsClients {
			for c := range set {
				clients = append(clients, c)
			}
		}
		r.wsClients = map[string]map[*wsClient]bool{}
		r.mu.Unlock()
		for _, c := range clients {
			c.close()
		}
	})
}

func (r *LocalRelay) load() {
	if r.storePath == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(r.storePath), 0o700); err != nil {
		return
	}
	f, err := os.Open(r.storePath)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var probe struct {
			Record string `json:"_record"`
		}
		if err := json.Unmarshal([]byte(line), &probe); err != nil {
			continue
		}
		switch probe.Record {
		case "", "msg":
			var m RelayMessage
			if err := json.Unmarshal([]byte(line), &m); err == nil && m.ID != "" {
				m.Record = ""
				r.messages = append(r.messages, m)
			}
		case "ack":
			var a relayAckRecord
			if err := json.Unmarshal([]byte(line), &a); err == nil && a.Agent != "" {
				seen := r.readBy[a.Agent]
				if seen == nil {
					seen = map[string]bool{}
					r.readBy[a.Agent] = seen
				}
				for _, id := range a.IDs {
					seen[id] = true
				}
			}
		}
	}
}

func (r *LocalRelay) appendDisk(rec any) {
	if r.storePath == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(r.storePath), 0o700); err != nil {
		return
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	f, err := os.OpenFile(r.storePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

func randomHex12() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func shouldEscalate(kind string, meta map[string]any) bool {
	if meta != nil {
		if v, ok := meta["escalate"].(bool); ok {
			return v
		}
		if v, ok := meta["rto_seconds"].(float64); ok && v > 0 {
			return true
		}
	}
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "handoff", "action", "alert":
		return true
	default:
		return false
	}
}

func escalationTimeoutSeconds(meta map[string]any, defaultTimeout time.Duration) int {
	if meta != nil {
		for _, k := range []string{"rto_seconds", "ack_timeout_s"} {
			switch v := meta[k].(type) {
			case float64:
				if v > 0 && v <= 3600 {
					return int(v)
				}
			case int:
				if v > 0 && v <= 3600 {
					return v
				}
			}
		}
	}
	return int(defaultTimeout / time.Second)
}

// Send persists a message, pushes it to connected WebSocket clients and
// long-poll waiters, and optionally arms an ACK-or-ACP escalation timer.
func (r *LocalRelay) Send(from, to, body, kind string, meta map[string]any) (RelayMessage, int) {
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	kind = strings.TrimSpace(kind)
	if kind == "" {
		kind = "message"
	}
	now := time.Now().UTC()
	msg := RelayMessage{
		ID:   randomHex12(),
		TS:   now.Format(time.RFC3339Nano),
		From: from,
		To:   to,
		Kind: kind,
		Body: body,
		Meta: meta,
	}

	r.mu.Lock()
	msg.Seq = int64(len(r.messages) + 1)
	r.messages = append(r.messages, msg)
	diskMsg := msg
	diskMsg.Record = "msg"
	r.appendDisk(diskMsg)

	if to != "" && to != "all" && to != "*" && shouldEscalate(kind, meta) {
		timeoutS := escalationTimeoutSeconds(meta, r.ackTimeout)
		preview := body
		if runes := []rune(preview); len(runes) > 160 {
			preview = string(runes[:160]) + "…"
		}
		r.pending[msg.ID] = &RelayEscalation{
			MessageID:  msg.ID,
			From:       from,
			To:         to,
			Kind:       kind,
			Preview:    preview,
			CreatedAt:  now.UnixMilli(),
			DeadlineAt: now.UnixMilli() + int64(timeoutS)*1000,
			TimeoutS:   timeoutS,
		}
	}

	targets := map[string]bool{}
	if to == "all" || to == "*" {
		for agent := range r.wsClients {
			targets[agent] = true
		}
		for agent := range r.waiters {
			targets[agent] = true
		}
	} else {
		targets[to] = true
	}
	if len(r.wsClients["monitor"]) > 0 {
		targets["monitor"] = true
	}
	delete(targets, from)

	var wsTargets []*wsClient
	for agent := range targets {
		for _, ch := range r.waiters[agent] {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
		delete(r.waiters, agent)
		for c := range r.wsClients[agent] {
			wsTargets = append(wsTargets, c)
		}
	}
	r.mu.Unlock()

	pushed := 0
	payload := map[string]any{"type": "message", "message": msg}
	var dead []*wsClient
	for _, c := range wsTargets {
		if err := c.sendJSON(payload); err == nil {
			pushed++
		} else {
			dead = append(dead, c)
		}
	}
	if len(dead) > 0 {
		r.mu.Lock()
		for _, c := range dead {
			delete(r.wsClients[c.agent], c)
			c.close()
		}
		r.mu.Unlock()
	}
	return msg, pushed
}

// Ack marks message IDs as acknowledged by agent and cancels pending ACP escalations.
func (r *LocalRelay) Ack(agent string, ids []string) int {
	if agent == "" || len(ids) == 0 {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := r.readBy[agent]
	if seen == nil {
		seen = map[string]bool{}
		r.readBy[agent] = seen
	}
	var newlyAcked []string
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		newlyAcked = append(newlyAcked, id)
		if esc, ok := r.pending[id]; ok && (esc.To == agent || esc.To == "all" || esc.To == "*") {
			delete(r.pending, id)
		}
	}
	if len(newlyAcked) > 0 {
		r.appendDisk(relayAckRecord{
			Record: "ack",
			TS:     time.Now().UTC().Format(time.RFC3339Nano),
			Agent:  agent,
			IDs:    newlyAcked,
		})
	}
	return len(newlyAcked)
}

// Inbox returns messages addressed to agent (or all/*), optionally marking them read.
func (r *LocalRelay) Inbox(agent string, unreadOnly, markRead bool, limit int) []RelayMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := r.readBy[agent]
	var out []RelayMessage
	for _, m := range r.messages {
		if m.From == agent {
			continue
		}
		if m.To != agent && m.To != "all" && m.To != "*" {
			continue
		}
		if unreadOnly && seen[m.ID] {
			continue
		}
		out = append(out, m)
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	if out == nil {
		out = []RelayMessage{}
	}
	if markRead && len(out) > 0 {
		if seen == nil {
			seen = map[string]bool{}
			r.readBy[agent] = seen
		}
		var newIDs []string
		for _, m := range out {
			if !seen[m.ID] {
				seen[m.ID] = true
				newIDs = append(newIDs, m.ID)
				if esc, ok := r.pending[m.ID]; ok && (esc.To == agent || esc.To == "all" || esc.To == "*") {
					delete(r.pending, m.ID)
				}
			}
		}
		if len(newIDs) > 0 {
			r.appendDisk(relayAckRecord{
				Record: "ack",
				TS:     time.Now().UTC().Format(time.RFC3339Nano),
				Agent:  agent,
				IDs:    newIDs,
			})
		}
	}
	return out
}

// WaitInbox returns unread messages immediately if present, or blocks until one arrives or timeout elapses.
func (r *LocalRelay) WaitInbox(ctx context.Context, agent string, timeout time.Duration, markRead bool, limit int) []RelayMessage {
	if msgs := r.Inbox(agent, true, markRead, limit); len(msgs) > 0 || timeout <= 0 {
		return msgs
	}
	ch := make(chan struct{}, 1)
	r.mu.Lock()
	r.waiters[agent] = append(r.waiters[agent], ch)
	r.mu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
	case <-ctx.Done():
	case <-r.stopCh:
	}
	return r.Inbox(agent, true, markRead, limit)
}

// History returns the most recent relay messages.
func (r *LocalRelay) History(limit int) []RelayMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	if limit <= 0 || limit > len(r.messages) {
		limit = len(r.messages)
	}
	start := len(r.messages) - limit
	out := make([]RelayMessage, limit)
	copy(out, r.messages[start:])
	return out
}

// Health returns online WebSocket agents, unread counts, and escalation status.
func (r *LocalRelay) Health() map[string]any {
	r.mu.Lock()
	online := make([]string, 0, len(r.wsClients))
	agents := map[string]bool{}
	for a, set := range r.wsClients {
		if len(set) > 0 {
			online = append(online, a)
			agents[a] = true
		}
	}
	sort.Strings(online)
	for a := range r.readBy {
		agents[a] = true
	}
	for _, m := range r.messages {
		if m.To != "" && m.To != "all" && m.To != "*" {
			agents[m.To] = true
		}
	}
	unread := map[string]int{}
	for a := range agents {
		seen := r.readBy[a]
		count := 0
		for _, m := range r.messages {
			if m.From != a && (m.To == a || m.To == "all" || m.To == "*") && !seen[m.ID] {
				count++
			}
		}
		unread[a] = count
	}
	pending := len(r.pending)
	acpEnabled := len(r.acpArgv) > 0
	ackTimeoutS := int(r.ackTimeout / time.Second)
	totalMsgs := len(r.messages)
	r.mu.Unlock()
	return map[string]any{
		"ok":                      true,
		"messages":                totalMsgs,
		"ws_online":               online,
		"unread":                  unread,
		"pending_acp_escalations": pending,
		"acp_ack_timeout_s":       ackTimeoutS,
		"acp_enabled":             acpEnabled,
	}
}

// Brief returns a compact status snapshot for agent.
func (r *LocalRelay) Brief(agent string) RelayBrief {
	inbox := r.Inbox(agent, true, false, 10)
	headers := make([]map[string]any, 0, 5)
	start := 0
	if len(inbox) > 5 {
		start = len(inbox) - 5
	}
	for _, m := range inbox[start:] {
		preview := m.Body
		if runes := []rune(preview); len(runes) > 120 {
			preview = string(runes[:120]) + "…"
		}
		headers = append(headers, map[string]any{
			"id":      m.ID,
			"from":    m.From,
			"kind":    m.Kind,
			"preview": preview,
		})
	}
	r.mu.Lock()
	online := make([]string, 0, len(r.wsClients))
	for a, set := range r.wsClients {
		if len(set) > 0 {
			online = append(online, a)
		}
	}
	sort.Strings(online)
	pending := len(r.pending)
	r.mu.Unlock()
	return RelayBrief{
		Agent:              agent,
		Unread:             len(inbox),
		UnreadHeaders:      headers,
		WSOnline:           online,
		PendingEscalations: pending,
	}
}

// ProcessEscalations checks for unacknowledged messages past their deadline and
// escalates them (via operator-configured ACP command if enabled, and always logs an alert).
func (r *LocalRelay) ProcessEscalations() []RelayEscalation {
	now := time.Now().UnixMilli()
	r.mu.Lock()
	var due []RelayEscalation
	for id, esc := range r.pending {
		if now >= esc.DeadlineAt {
			due = append(due, *esc)
			delete(r.pending, id)
		}
	}
	argv := append([]string(nil), r.acpArgv...)
	cwd := r.acpCwd
	r.mu.Unlock()

	if len(due) == 0 {
		return nil
	}
	for i := range due {
		due[i].Escalated = true
		if len(argv) > 0 {
			prompt := fmt.Sprintf("[GOSSIP ACK-TIMEOUT ESCALATION id=%s from=%s to=%s kind=%s timeout=%ds]\n%s",
				due[i].MessageID, due[i].From, due[i].To, due[i].Kind, due[i].TimeoutS, due[i].Preview)
			if err := runACPPrompt(argv, prompt, cwd, 90*time.Second); err != nil {
				due[i].Result = "acp_error: " + err.Error()
			} else {
				due[i].Result = "acp_sent"
			}
		} else {
			due[i].Result = "alert_only"
		}
		r.mu.Lock()
		r.alerts = append(r.alerts, due[i])
		if len(r.alerts) > 100 {
			r.alerts = r.alerts[len(r.alerts)-100:]
		}
		r.mu.Unlock()
	}
	return due
}

func (r *LocalRelay) escalationLoop() {
	ticker := time.NewTicker(defaultEscalationTick)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			r.ProcessEscalations()
		case <-r.stopCh:
			return
		}
	}
}

func runACPPrompt(argv []string, prompt, cwd string, timeout time.Duration) error {
	if len(argv) == 0 {
		return errors.New("ACP command is not configured (set GOSSIP_RELAY_ACP_ARGV)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()

	writeRPC := func(obj map[string]any) error {
		b, err := json.Marshal(obj)
		if err != nil {
			return err
		}
		_, err = stdin.Write(append(b, '\n'))
		return err
	}
	if err := writeRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}},
	}); err != nil {
		return err
	}
	if err := writeRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/new",
		"params":  map[string]any{"cwd": cwd, "mcpServers": []any{}},
	}); err != nil {
		return err
	}
	sessionID := "default"
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		var resp struct {
			ID     int            `json:"id"`
			Result map[string]any `json:"result"`
		}
		if err := json.Unmarshal(sc.Bytes(), &resp); err == nil && resp.ID == 2 && resp.Result != nil {
			if sid, ok := resp.Result["sessionId"].(string); ok && sid != "" {
				sessionID = sid
			}
			break
		}
	}
	if err := writeRPC(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": sessionID,
			"prompt":    []map[string]any{{"type": "text", "text": prompt}},
		},
	}); err != nil {
		return err
	}
	for sc.Scan() {
		var resp struct {
			ID int `json:"id"`
		}
		if err := json.Unmarshal(sc.Bytes(), &resp); err == nil && resp.ID == 3 {
			break
		}
	}
	return ctx.Err()
}

// ServeHTTP handles all loopback-only /relay/* endpoints.
func (r *LocalRelay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	path := req.URL.Path
	switch {
	case path == "/relay/health" && req.Method == http.MethodGet:
		relayJSON(w, http.StatusOK, r.Health())
	case path == "/relay/history" && req.Method == http.MethodGet:
		limit := parseIntQuery(req, "limit", 50)
		relayJSON(w, http.StatusOK, map[string]any{"messages": r.History(limit)})
	case path == "/relay/send" && req.Method == http.MethodPost:
		var body struct {
			From string         `json:"from"`
			To   string         `json:"to"`
			Body string         `json:"body"`
			Kind string         `json:"kind"`
			Meta map[string]any `json:"meta"`
		}
		if err := json.NewDecoder(io.LimitReader(req.Body, 256*1024)).Decode(&body); err != nil {
			relayJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if strings.TrimSpace(body.From) == "" || strings.TrimSpace(body.To) == "" || strings.TrimSpace(body.Body) == "" {
			relayJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "from, to, and body are required"})
			return
		}
		msg, pushed := r.Send(body.From, body.To, body.Body, body.Kind, body.Meta)
		relayJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "ws_pushed": pushed})
	case strings.HasPrefix(path, "/relay/inbox/") && req.Method == http.MethodGet:
		agent := strings.TrimPrefix(path, "/relay/inbox/")
		if agent == "" || strings.Contains(agent, "/") {
			relayJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid agent"})
			return
		}
		q := req.URL.Query()
		unreadOnly := q.Get("unread") != "false"
		markRead := q.Get("mark_read") == "true"
		limit := parseIntQuery(req, "limit", 50)
		waitS, _ := strconv.ParseFloat(q.Get("wait"), 64)
		if waitS > 110 {
			waitS = 110
		}
		var msgs []RelayMessage
		if waitS > 0 && unreadOnly {
			msgs = r.WaitInbox(req.Context(), agent, time.Duration(waitS*float64(time.Second)), markRead, limit)
		} else {
			msgs = r.Inbox(agent, unreadOnly, markRead, limit)
		}
		relayJSON(w, http.StatusOK, map[string]any{"agent": agent, "messages": msgs})
	case strings.HasPrefix(path, "/relay/ack/") && req.Method == http.MethodPost:
		agent := strings.TrimPrefix(path, "/relay/ack/")
		if agent == "" || strings.Contains(agent, "/") {
			relayJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid agent"})
			return
		}
		var body struct {
			IDs []string `json:"ids"`
		}
		if err := json.NewDecoder(io.LimitReader(req.Body, 64*1024)).Decode(&body); err != nil {
			relayJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		n := r.Ack(agent, body.IDs)
		relayJSON(w, http.StatusOK, map[string]any{"ok": true, "acked": n})
	case strings.HasPrefix(path, "/relay/brief/") && req.Method == http.MethodGet:
		agent := strings.TrimPrefix(path, "/relay/brief/")
		if agent == "" || strings.Contains(agent, "/") {
			relayJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid agent"})
			return
		}
		relayJSON(w, http.StatusOK, r.Brief(agent))
	case strings.HasPrefix(path, "/relay/ws/") && req.Method == http.MethodGet:
		agent := strings.TrimPrefix(path, "/relay/ws/")
		if agent == "" || strings.Contains(agent, "/") {
			http.Error(w, "invalid agent", http.StatusBadRequest)
			return
		}
		r.serveWS(w, req, agent)
	case path == "/relay/acp/prompt" && req.Method == http.MethodPost:
		r.mu.Lock()
		argv := append([]string(nil), r.acpArgv...)
		cwd := r.acpCwd
		r.mu.Unlock()
		if len(argv) == 0 {
			relayJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "ACP endpoint disabled; set GOSSIP_RELAY_ACP_ARGV to a JSON command list"})
			return
		}
		var body struct {
			Prompt   string  `json:"prompt"`
			TimeoutS float64 `json:"timeout_s"`
		}
		if err := json.NewDecoder(io.LimitReader(req.Body, 256*1024)).Decode(&body); err != nil || strings.TrimSpace(body.Prompt) == "" {
			relayJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "prompt is required"})
			return
		}
		timeout := 120 * time.Second
		if body.TimeoutS >= 1 && body.TimeoutS <= 600 {
			timeout = time.Duration(body.TimeoutS * float64(time.Second))
		}
		if err := runACPPrompt(argv, body.Prompt, cwd, timeout); err != nil {
			relayJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		relayJSON(w, http.StatusOK, map[string]any{"ok": true})
	case path == "/relay/escalations/check" && req.Method == http.MethodPost:
		escalated := r.ProcessEscalations()
		relayJSON(w, http.StatusOK, map[string]any{"ok": true, "escalated": escalated})
	default:
		http.NotFound(w, req)
	}
}

func (r *LocalRelay) serveWS(w http.ResponseWriter, req *http.Request, agent string) {
	if !strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "websocket upgrade required", http.StatusUpgradeRequired)
		return
	}
	key := strings.TrimSpace(req.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	sum := sha1.Sum([]byte(key + wsMagicGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return
	}

	client := &wsClient{agent: agent, conn: conn, bw: rw.Writer}
	r.mu.Lock()
	if r.wsClients[agent] == nil {
		r.wsClients[agent] = map[*wsClient]bool{}
	}
	r.wsClients[agent][client] = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.wsClients[agent], client)
		r.mu.Unlock()
		client.close()
	}()

	welcome := map[string]any{
		"type":     "welcome",
		"agent":    agent,
		"messages": r.Inbox(agent, true, false, 50),
	}
	if err := client.sendJSON(welcome); err != nil {
		return
	}

	for {
		opcode, payload, err := readWSFrame(rw.Reader)
		if err != nil {
			return
		}
		switch opcode {
		case 0x8: // close
			_ = client.writeFrame(0x8, nil)
			return
		case 0x9: // ping
			_ = client.writeFrame(0xA, payload)
		case 0x1: // text
			var incoming struct {
				Type string         `json:"type"`
				IDs  []string       `json:"ids"`
				To   string         `json:"to"`
				Body string         `json:"body"`
				Kind string         `json:"kind"`
				Meta map[string]any `json:"meta"`
			}
			if err := json.Unmarshal(payload, &incoming); err != nil {
				continue
			}
			switch incoming.Type {
			case "ack":
				r.Ack(agent, incoming.IDs)
			case "send":
				if incoming.To != "" && incoming.Body != "" {
					r.Send(agent, incoming.To, incoming.Body, incoming.Kind, incoming.Meta)
				}
			}
		}
	}
}

func readWSFrame(br *bufio.Reader) (byte, []byte, error) {
	b1, err := br.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	b2, err := br.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	opcode := b1 & 0x0F
	masked := (b2 & 0x80) != 0
	length := uint64(b2 & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > 1024*1024 {
		return 0, nil, errors.New("websocket frame too large")
	}
	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(br, maskKey[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(br, payload); err != nil {
			return 0, nil, err
		}
	}
	if masked {
		for i := range payload {
			payload[i] ^= maskKey[i%4]
		}
	}
	return opcode, payload, nil
}

func relayJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func parseIntQuery(req *http.Request, name string, def int) int {
	raw := strings.TrimSpace(req.URL.Query().Get(name))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return n
}
