package network

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sijms/go-ora/v3/configurations"
	"github.com/sijms/go-ora/v3/trace"
)

func makeTestAcceptPacket() []byte {
	p := make([]byte, 40)
	binary.BigEndian.PutUint16(p[0:], 40)
	p[4] = byte(ACCEPT)
	binary.BigEndian.PutUint16(p[8:], 315)
	binary.BigEndian.PutUint16(p[20:], 40)
	binary.BigEndian.PutUint32(p[32:], 8192)
	binary.BigEndian.PutUint32(p[36:], 8192)
	return p
}

func newPipeSession(t *testing.T, v315 bool) (*Session, net.Conn) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	s := NewSession(&configurations.ConnectionConfig{}, trace.NilTracer())
	s.conn, s.reader = client, bufio.NewReader(client)
	if v315 {
		s.Context.handshakeComplete, s.Context.Version = true, 315
	}
	return s, server
}

type scriptedReadConn struct {
	net.Conn
	steps []struct {
		data []byte
		err  error
	}
}

func (c *scriptedReadConn) Read(b []byte) (int, error) {
	if len(c.steps) == 0 {
		return 0, io.EOF
	}
	step := c.steps[0]
	c.steps = c.steps[1:]
	return copy(b, step.data), step.err
}
func (c *scriptedReadConn) SetReadDeadline(time.Time) error { return nil }

func TestSessionReadAllAndPacketDataBounds(t *testing.T) {
	t.Run("ReadAllBounds", func(t *testing.T) {
		s, _ := newPipeSession(t, false)
		if err := s.readAll(0); err != nil || s.remainingBytes != 0 {
			t.Errorf("readAll(0) = (%v, rem=%d), want (nil, 0)", err, s.remainingBytes)
		}
		for _, sz := range []int{-1, int(maxTNSPacketLength) + 1} {
			if err := s.readAll(sz); err == nil {
				t.Errorf("readAll(%d) succeeded, want error", sz)
			}
		}
		if strconv.IntSize == 64 {
			if err := s.readAll(int(uint64(1)<<32 + 16)); err == nil {
				t.Error("readAll(1<<32+16) succeeded, want error (must not truncate uint32)")
			}
		}
	})

	t.Run("ReadPacketDataLengthBounds", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			v315    bool
			packet  []byte
			wantErr bool
		}{
			{"LengthLessThan8", false, []byte{0, 4, 0, 0, byte(DATA), 0, 0, 0}, true},
			{"HeaderOnlyLength8", false, []byte{0, 8, 0, 0, byte(RESEND), 0, 0, 0}, false},
			{"V315OversizedOOM", true, []byte{0x01, 0x00, 0x00, 0x00, byte(DATA), 0, 0, 0}, true},
			{"V315ValidPacket", true, []byte{0, 0, 0, 12, byte(DATA), 0, 0, 0, 0, 0, 'o', 'k'}, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, srv := newPipeSession(t, tc.v315)
				go func() { _, _ = srv.Write(tc.packet) }()
				if err := s.readPacketData(); (err != nil) != tc.wantErr {
					t.Fatalf("readPacketData(%s) err = %v, wantErr=%v", tc.name, err, tc.wantErr)
				}
				if !tc.wantErr && !bytes.Equal(s.lastPacket.Bytes(), tc.packet) {
					t.Errorf("lastPacket = %x, want %x", s.lastPacket.Bytes(), tc.packet)
				}
			})
		}
	})

	t.Run("MidHeaderResumeReadsBody", func(t *testing.T) {
		pkt := []byte{0, 12, 0, 0, byte(DATA), 0, 0, 0, 0, 0, 'h', 'i'}
		stub := &scriptedReadConn{steps: []struct {
			data []byte
			err  error
		}{{data: pkt[:3]}, {err: os.ErrDeadlineExceeded}, {data: pkt[3:]}}}
		s := NewSession(&configurations.ConnectionConfig{}, trace.NilTracer())
		s.conn, s.reader = stub, bufio.NewReader(stub)

		if err := s.readPacketData(); err == nil {
			t.Fatal("first readPacketData() succeeded, want timeout mid-header")
		}
		if s.lastPacket.Len() != 3 || s.remainingBytes != 5 {
			t.Fatalf("after mid-header timeout: lastPacket.Len()=%d remainingBytes=%d, want 3 and 5", s.lastPacket.Len(), s.remainingBytes)
		}
		if err := s.readPacketData(); err != nil || s.remainingBytes != 0 || !bytes.Equal(s.lastPacket.Bytes(), pkt) {
			t.Errorf("resumed readPacketData() = (err=%v, rem=%d, pkt=%x), want (nil, 0, %x)", err, s.remainingBytes, s.lastPacket.Bytes(), pkt)
		}
	})

	t.Run("ZeroByteHeaderEOFClearsRemainingBytes", func(t *testing.T) {
		stub := &scriptedReadConn{}
		s := NewSession(&configurations.ConnectionConfig{}, trace.NilTracer())
		s.conn, s.reader = stub, bufio.NewReader(stub)
		if err := s.readPacketData(); err == nil || s.remainingBytes != 0 {
			t.Errorf("readPacketData(0-byte EOF) = (err=%v, rem=%d), want (err, 0)", err, s.remainingBytes)
		}
	})
}

func TestPacketConstructorsAndReadPacketBounds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func([]byte) []byte
		wantNil bool
	}{
		{"Valid", func(p []byte) []byte { return p }, false},
		{"ValidV314_32Bytes", func(p []byte) []byte {
			p = p[:32]
			binary.BigEndian.PutUint16(p[0:], 32)
			binary.BigEndian.PutUint16(p[8:], 314)
			binary.BigEndian.PutUint16(p[12:], 8192)
			binary.BigEndian.PutUint16(p[14:], 8192)
			binary.BigEndian.PutUint16(p[20:], 32)
			return p
		}, false},
		{"SDU64", func(p []byte) []byte { binary.BigEndian.PutUint32(p[32:], 64); return p }, true},
		{"TruncatedV315", func(p []byte) []byte { p = p[:36]; binary.BigEndian.PutUint16(p[20:], 36); return p }, true},
		{"BadOffset", func(p []byte) []byte { binary.BigEndian.PutUint16(p[20:], 999); return p }, true},
		{"ShortSID", func(p []byte) []byte { p[5] = 1; binary.BigEndian.PutUint16(p[0:], 12); return p }, true},
		{"OverlongSID", func(p []byte) []byte { p[5] = 1; binary.BigEndian.PutUint16(p[0:], 100); return p }, true},
		{"ShortV319UUID", func(p []byte) []byte {
			binary.BigEndian.PutUint16(p[0:], 100)
			binary.BigEndian.PutUint16(p[8:], 319)
			return p
		}, false},
		{"HugeSDU", func(p []byte) []byte {
			binary.BigEndian.PutUint32(p[32:], maxTNSPacketLength+1)
			binary.BigEndian.PutUint32(p[36:], maxTNSPacketLength+1)
			return p
		}, true},
		{"ReconWrapIgnored", func(p []byte) []byte {
			binary.BigEndian.PutUint16(p[28:], 65530)
			binary.BigEndian.PutUint16(p[30:], 10)
			return p
		}, false},
	} {
		if got := newAcceptPacketFromData(tc.mutate(makeTestAcceptPacket()), &configurations.ConnectionConfig{}); (got == nil) != tc.wantNil {
			t.Errorf("newAcceptPacketFromData(%s) nil=%v, want %v", tc.name, got == nil, tc.wantNil)
		}
	}

	// REFUSE uint16 wraparound (12 + 65530 wraps in uint16).
	refuse := make([]byte, 14)
	refuse[4] = byte(REFUSE)
	binary.BigEndian.PutUint16(refuse[10:], 65530)
	if p := newRefusePacketFromData(refuse); p == nil || p.message != "" {
		t.Errorf("REFUSE overflow = %+v, want non-nil empty message", p)
	}

	readPipe := func(t *testing.T, v315 bool, closeAfter bool, pkts ...[]byte) (PacketInterface, error) {
		t.Helper()
		s, srv := newPipeSession(t, v315)
		go func() {
			for _, pkt := range pkts {
				_, _ = srv.Write(pkt)
			}
			if closeAfter {
				_ = srv.Close()
			}
		}()
		return s.readPacket()
	}

	for _, tc := range []struct {
		name  string
		close bool
		pkt   []byte
	}{
		{"ShortREFUSE", false, []byte{0, 8, 0, 0, byte(REFUSE), 0, 0, 0}},
		{"ShortMARKER", false, []byte{0, 10, 0, 0, byte(MARKER), 0, 0, 0, 0, 0}},
		{"ShortREDIRECT", false, []byte{0, 8, 0, 0, byte(REDIRECT), 0, 0, 0}},
		{"OverlongInlineREDIRECT", false, []byte{0, 14, 0, 0, byte(REDIRECT), 0, 0, 0, 0, 100, 'a', 'b', 'c', 'd'}},
		{"SeparateDataREDIRECTEOF", true, []byte{0, 10, 0, 0, byte(REDIRECT), 0, 0, 0, 0, 0}},
	} {
		if pck, err := readPipe(t, false, tc.close, tc.pkt); err == nil || pck != nil {
			t.Errorf("readPacket(%s) = (%v, %v), want (nil, err)", tc.name, pck, err)
		}
	}

	// Separate-DATA REDIRECT and >64 KiB Version>=315 inline REDIRECT.
	const addrPayload = "(ADDRESS=(HOST=127.0.0.1))"
	dataPkt := make([]byte, 10+len(addrPayload))
	binary.BigEndian.PutUint16(dataPkt[0:], uint16(len(dataPkt)))
	dataPkt[4] = byte(DATA)
	copy(dataPkt[10:], addrPayload)
	if pck, err := readPipe(t, false, false, []byte{0, 10, 0, 0, byte(REDIRECT), 0, 0, 0, 0, 0}, dataPkt); err != nil {
		t.Fatalf("readPacket(separate-DATA REDIRECT) failed: %v", err)
	} else if rp, ok := pck.(*RedirectPacket); !ok || rp.redirectAddr != addrPayload || rp.length != 10 {
		t.Errorf("readPacket(separate-DATA REDIRECT) = %T (%+v), want addr %q and length 10", pck, pck, addrPayload)
	}

	bigRedir := make([]byte, 65540)
	binary.BigEndian.PutUint32(bigRedir[0:], uint32(len(bigRedir)))
	bigRedir[4] = byte(REDIRECT)
	binary.BigEndian.PutUint16(bigRedir[8:], 65530)
	copy(bigRedir[10:], addrPayload)
	if pck, err := readPipe(t, true, false, bigRedir); err != nil {
		t.Fatalf("readPacket(>64KiB REDIRECT) failed: %v", err)
	} else if rp, ok := pck.(*RedirectPacket); !ok || !strings.HasPrefix(rp.redirectAddr, addrPayload) || rp.length != uint32(len(bigRedir)) {
		t.Errorf("readPacket(>64KiB REDIRECT) = %T (%+v), want RedirectPacket with address and length %d", pck, pck, len(bigRedir))
	}
}

func TestSessionReadPacketResendCap(t *testing.T) {
	resendPkt := []byte{0, 8, 0, 0, byte(RESEND), 0, 0, 0}
	dataPkt := []byte{0, 12, 0, 0, byte(DATA), 0, 0, 0, 0, 0, 'o', 'k'}
	for _, tc := range []struct {
		name    string
		resends int
		wantErr bool
	}{
		{"FiveResendsAllowed", maxResendPackets, false},
		{"SixthResendRejected", maxResendPackets + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, srv := newPipeSession(t, false)
			go func() {
				for i := 0; i < tc.resends; i++ {
					_, _ = srv.Write(resendPkt)
				}
				if !tc.wantErr {
					_, _ = srv.Write(dataPkt)
				}
			}()
			_, err := s.readPacket()
			if tc.wantErr && (err == nil || !strings.Contains(err.Error(), "RESEND")) {
				t.Fatalf("readPacket() err = %v, want RESEND cap error", err)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("readPacket() failed: %v", err)
			}
		})
	}
}

func TestSessionConnectInvalidAcceptLeavesMutexUnlocked(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	go func() {
		conn, err := lis.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Read(make([]byte, 4096))
		_, _ = conn.Write([]byte{0, 10, 0, 0, byte(ACCEPT), 0, 0, 0, 0, 0})
	}()

	cfg := &configurations.ConnectionConfig{
		DatabaseInfo: configurations.DatabaseInfo{
			Servers:     []configurations.ServerAddr{{Addr: "127.0.0.1", Port: lis.Addr().(*net.TCPAddr).Port, Protocol: "tcp"}},
			ServiceName: "ORCL",
		},
		SessionInfo: configurations.SessionInfo{
			SessionDataUnitSize: 8192, TransportDataUnitSize: 8192,
			Timeout: 2 * time.Second, ConnectTimeout: 2 * time.Second,
		},
	}
	s := NewSession(cfg, trace.NilTracer())
	defer s.Disconnect()
	if err := s.Connect(context.Background()); err == nil || !strings.Contains(err.Error(), "invalid accept packet") {
		t.Fatalf("Connect() err = %v, want invalid accept packet error", err)
	}
	// Verify session.mu is not left locked (ResetBuffer acquires session.mu).
	s.ResetBuffer()
}
