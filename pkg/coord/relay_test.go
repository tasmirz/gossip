package coord_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tasmirz/gossip/pkg/coord"
)

func TestLocalRelaySendWaitAckAndEscalation(t *testing.T) {
	relay := coord.NewLocalRelay(t.TempDir() + "/messages.jsonl")
	defer relay.Close()

	// 1. WaitInbox wakes up immediately when a message arrives.
	done := make(chan []coord.RelayMessage, 1)
	go func() {
		done <- relay.WaitInbox(context.Background(), "codex", 3*time.Second, false, 10)
	}()
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	msg, _ := relay.Send("antigravity", "codex", "Please inspect patch", "handoff", map[string]any{"rto_seconds": 1})
	msgs := <-done
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("expected instant wakeup, took %v", time.Since(start))
	}
	if len(msgs) != 1 || msgs[0].ID != msg.ID {
		t.Fatalf("unexpected WaitInbox messages: %+v", msgs)
	}

	// 2. ACK cancels the pending escalation.
	if n := relay.Ack("codex", []string{msg.ID}); n != 1 {
		t.Fatalf("expected 1 acked, got %d", n)
	}
	time.Sleep(1100 * time.Millisecond)
	if esc := relay.ProcessEscalations(); len(esc) != 0 {
		t.Fatalf("expected acked message not to escalate, got %+v", esc)
	}

	// 3. Unacked handoff escalates once deadline passes.
	unacked, _ := relay.Send("antigravity", "claude", "Urgent review", "handoff", map[string]any{"rto_seconds": 1})
	time.Sleep(1100 * time.Millisecond)
	esc := relay.ProcessEscalations()
	if len(esc) != 1 || esc[0].MessageID != unacked.ID || !esc[0].Escalated {
		t.Fatalf("expected escalation for unacked message %s, got %+v", unacked.ID, esc)
	}
}

func TestLocalRelayWebSocketAndLoopbackGuard(t *testing.T) {
	s, _, _, _, _ := setup(t)
	relay := coord.NewLocalRelay("")
	defer relay.Close()

	web := coord.NewWebHandler(s)
	web.SetRelay(relay)
	srv := httptest.NewServer(web)
	defer srv.Close()

	// Forwarded header must be rejected on /relay/*.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/relay/health", nil)
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for forwarded /relay/health, got %d", resp.StatusCode)
	}

	// Plain loopback /relay/health succeeds.
	resp, err = http.Get(srv.URL + "/relay/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for /relay/health, got %d", resp.StatusCode)
	}

	// Connect over RFC 6455 WebSocket to /relay/ws/antigravity.
	addr := strings.TrimPrefix(srv.URL, "http://")
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	wsKey := base64.StdEncoding.EncodeToString(keyBytes[:])
	hs := "GET /relay/ws/antigravity HTTP/1.1\r\nHost: " + addr + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: " + wsKey + "\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(hs)); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101") {
		t.Fatalf("unexpected WS status: %q err=%v", statusLine, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}

	readFrame := func() map[string]any {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		b1, err := br.ReadByte()
		if err != nil {
			t.Fatalf("read b1: %v", err)
		}
		if b1&0x0F != 0x1 {
			t.Fatalf("expected text frame, got opcode %d", b1&0x0F)
		}
		b2, err := br.ReadByte()
		if err != nil {
			t.Fatalf("read b2: %v", err)
		}
		n := int(b2 & 0x7F)
		if n == 126 {
			var ext [2]byte
			_, err = br.Read(ext[:])
			if err != nil {
				t.Fatal(err)
			}
			n = int(binary.BigEndian.Uint16(ext[:]))
		}
		buf := make([]byte, n)
		for read := 0; read < n; {
			k, err := br.Read(buf[read:])
			if err != nil {
				t.Fatal(err)
			}
			read += k
		}
		var out map[string]any
		if err := json.Unmarshal(buf, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	welcome := readFrame()
	if welcome["type"] != "welcome" {
		t.Fatalf("expected welcome frame, got %+v", welcome)
	}

	sent, pushed := relay.Send("codex", "antigravity", "hello over ws", "message", nil)
	if pushed != 1 {
		t.Fatalf("expected 1 WS push, got %d", pushed)
	}
	live := readFrame()
	if live["type"] != "message" {
		t.Fatalf("expected message frame, got %+v", live)
	}
	msgMap := live["message"].(map[string]any)
	if msgMap["id"] != sent.ID || msgMap["body"] != "hello over ws" {
		t.Fatalf("unexpected pushed message: %+v", msgMap)
	}
}
