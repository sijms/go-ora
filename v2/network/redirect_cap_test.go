package network

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sijms/go-ora/v2/configurations"
	"github.com/sijms/go-ora/v2/trace"
)

func TestSessionConnect_RedirectCap(t *testing.T) {
	makeAccept := func() []byte {
		p := make([]byte, 40)
		binary.BigEndian.PutUint16(p[0:], 40)
		p[4] = byte(ACCEPT)
		binary.BigEndian.PutUint16(p[8:], 315)
		binary.BigEndian.PutUint16(p[20:], 40)
		binary.BigEndian.PutUint32(p[32:], 8192)
		binary.BigEndian.PutUint32(p[36:], 8192)
		return p
	}
	makeRedirect := func(addr string) []byte {
		p := make([]byte, 10+len(addr))
		binary.BigEndian.PutUint16(p[0:], uint16(len(p)))
		p[4] = byte(REDIRECT)
		binary.BigEndian.PutUint16(p[8:], uint16(len(addr)))
		copy(p[10:], addr)
		return p
	}
	refusePkt := []byte{0, 12, 0, 0, byte(REFUSE), 0, 0, 0, 0, 0, 0, 0}

	runCase := func(t *testing.T, buildResponses func(port int) [][]byte) (*Session, error) {
		t.Helper()
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := lis.Addr().(*net.TCPAddr).Port
		responses := buildResponses(port)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, resp := range responses {
				conn, err := lis.Accept()
				if err != nil {
					return
				}
				hdr := make([]byte, 8)
				if _, err := io.ReadFull(conn, hdr); err == nil {
					pktLen := int(binary.BigEndian.Uint16(hdr[:2]))
					if pktLen > 8 {
						_, _ = io.ReadFull(conn, make([]byte, pktLen-8))
					}
					if pktLen == 70 {
						if _, err := io.ReadFull(conn, hdr); err == nil {
							dataLen := int(binary.BigEndian.Uint16(hdr[:2]))
							if dataLen > 8 {
								_, _ = io.ReadFull(conn, make([]byte, dataLen-8))
							}
						}
					}
					_, _ = conn.Write(resp)
				}
				_ = conn.Close()
			}
		}()
		t.Cleanup(func() {
			_ = lis.Close()
			wg.Wait()
		})
		cfg := &configurations.ConnectionConfig{
			DatabaseInfo: configurations.DatabaseInfo{
				Servers:     []configurations.ServerAddr{{Addr: "127.0.0.1", Port: port, Protocol: "tcp"}},
				ServiceName: "ORCL",
			},
			SessionInfo: configurations.SessionInfo{
				SessionDataUnitSize: 8192, TransportDataUnitSize: 8192,
				Timeout: 2 * time.Second, ConnectTimeout: 2 * time.Second,
			},
		}
		s := NewSession(cfg, trace.NilTracer())
		t.Cleanup(s.Disconnect)
		return s, s.Connect(context.Background())
	}

	assertDisconnected := func(t *testing.T, s *Session) {
		t.Helper()
		s.mu.Lock()
		open := s.conn != nil || s.sslConn != nil
		s.mu.Unlock()
		if open {
			t.Error("session connection left open after redirect error")
		}
	}

	t.Run("FiveRedirectsAllowed", func(t *testing.T) {
		s, err := runCase(t, func(port int) [][]byte {
			redir := makeRedirect(fmt.Sprintf("(ADDRESS=(PROTOCOL=tcp)(HOST=127.0.0.1)(PORT=%d))", port))
			resps := make([][]byte, 0, maxRedirectHops+1)
			for i := 0; i < maxRedirectHops; i++ {
				resps = append(resps, redir)
			}
			return append(resps, makeAccept())
		})
		if err != nil {
			t.Fatalf("Connect() failed after %d redirects: %v", maxRedirectHops, err)
		}
		if !s.Context.handshakeComplete {
			t.Error("handshakeComplete = false, want true")
		}
	})

	t.Run("SixthRedirectRejected", func(t *testing.T) {
		s, err := runCase(t, func(port int) [][]byte {
			redir := makeRedirect(fmt.Sprintf("(ADDRESS=(PROTOCOL=tcp)(HOST=127.0.0.1)(PORT=%d))", port))
			resps := make([][]byte, 0, maxRedirectHops+2)
			for i := 0; i <= maxRedirectHops; i++ {
				resps = append(resps, redir)
			}
			return append(resps, makeAccept())
		})
		if err == nil || !strings.Contains(err.Error(), "exceeded maximum listener redirect hops") {
			t.Fatalf("Connect() err = %v, want redirect cap error", err)
		}
		assertDisconnected(t, s)
	})

	t.Run("InvalidRedirectAddressDisconnects", func(t *testing.T) {
		s, err := runCase(t, func(int) [][]byte {
			return [][]byte{makeRedirect("not-an-address")}
		})
		if err == nil {
			t.Fatal("Connect() succeeded on invalid redirect address, want error")
		}
		assertDisconnected(t, s)
	})

	t.Run("RefuseRetryPreservesRedirectHops", func(t *testing.T) {
		s, err := runCase(t, func(port int) [][]byte {
			single := fmt.Sprintf("(ADDRESS=(PROTOCOL=tcp)(HOST=127.0.0.1)(PORT=%d))", port)
			redirOne := makeRedirect(single)
			redirTwo := makeRedirect(single + single)
			resps := make([][]byte, 0, maxRedirectHops+3)
			for i := 0; i < maxRedirectHops-1; i++ {
				resps = append(resps, redirOne)
			}
			// 5th redirect supplies two servers; server 1 sends REFUSE so Connect
			// fails over to server 2, which sends a 6th REDIRECT.
			return append(resps, redirTwo, refusePkt, redirOne, makeAccept())
		})
		if err == nil || !strings.Contains(err.Error(), "exceeded maximum listener redirect hops") {
			t.Fatalf("Connect() err = %v, want redirect cap error after REFUSE failover", err)
		}
		assertDisconnected(t, s)
	})
}
