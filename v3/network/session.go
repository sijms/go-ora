package network

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"database/sql/driver"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/sijms/go-ora/v3/configurations"

	"github.com/sijms/go-ora/v3/trace"

	"github.com/sijms/go-ora/v3/converters"
)

// var ErrConnectionReset error = errors.New("connection reset")
var read_buffer_size = 0x4000

//type Data interface {
//	Write(session *Session) error
//	Read(session *Session) error
//}

type SessionState struct {
	summary   *SummaryObject
	sendPcks  []PacketInterface
	InBuffer  *bytes.Buffer
	OutBuffer *bytes.Buffer
}

type Session struct {
	mu                sync.Mutex
	conn              net.Conn
	sslConn           *tls.Conn
	reader            *bufio.Reader
	remainingBytes    int
	lastPacket        bytes.Buffer
	Context           *SessionContext
	sendPcks          []PacketInterface
	breakIndex        int
	TimeZone          []byte
	HasEOSCapability  bool
	HasFSAPCapability bool
	Summary           *SummaryObject
	states            []SessionState
	StrConv           converters.IStringConverter
	breakConn         bool
	breakPending      bool                            // a break was sent and the server has not answered it
	watchers          map[chan struct{}]chan struct{} // closed when the watcher of a context has ended
	Connected         bool
	SSL               struct {
		CertificateRequest []*x509.CertificateRequest
		PrivateKeys        []*rsa.PrivateKey
		Certificates       []*x509.Certificate
		roots              *x509.CertPool
		tlsCertificates    []tls.Certificate
	}
	tracer trace.Tracer
	basicSession
}

func NewSessionWithInputBufferForDebug(input []byte) *Session {
	options := &configurations.ConnectionConfig{
		AdvNegoServiceInfo: configurations.AdvNegoServiceInfo{AuthService: nil},
		SessionInfo: configurations.SessionInfo{
			SessionDataUnitSize:   0xFFFF,
			TransportDataUnitSize: 0xFFFF,
		},
	}
	ret := &Session{
		// ctx:        context.Background(),
		conn:       nil,
		lastPacket: bytes.Buffer{},
		// connOption:      *connOption,
		Context: NewSessionContext(options),
		Summary: nil,
		tracer:  trace.NilTracer(),
	}
	ret.inBuffer = bytes.NewBuffer(input)
	ret.UseBigClrChunks = false
	ret.ClrChunkSize = 0x40
	return ret
}

func NewSession(config *configurations.ConnectionConfig, tracer trace.Tracer) *Session {
	ret := &Session{
		conn:       nil,
		Context:    NewSessionContext(config),
		Summary:    nil,
		lastPacket: bytes.Buffer{},
		tracer:     tracer,
	}
	ret.inBuffer = &bytes.Buffer{}
	ret.outBuffer = &bytes.Buffer{}
	ret.UseBigClrChunks = false
	ret.ClrChunkSize = 0x40
	ret.terminal = ret
	//ret.TTCVersion = 24
	return ret
}

// SaveState save current session state and accept new state
// if new state is nil the session will be reset
func (session *Session) SaveState(newState *SessionState) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.states = append(session.states, SessionState{
		summary:   session.Summary,
		sendPcks:  session.sendPcks,
		InBuffer:  session.inBuffer,
		OutBuffer: session.outBuffer,
	})
	if newState == nil {
		session.Summary = nil
		session.sendPcks = nil
		session.inBuffer = &bytes.Buffer{}
		session.outBuffer = &bytes.Buffer{}
	} else {
		session.Summary = newState.summary
		session.sendPcks = newState.sendPcks
		session.inBuffer = newState.InBuffer
		session.outBuffer = newState.OutBuffer
	}
}

// LoadState load last saved session state and return the current state
// if this is the only session state available set session state memory to nil
func (session *Session) LoadState() (oldState *SessionState) {
	index := len(session.states) - 1
	if index >= 0 {
		oldState = &session.states[index]
	}
	if index >= 0 {
		currentState := session.states[index]
		session.Summary = currentState.summary
		session.sendPcks = currentState.sendPcks
		session.inBuffer = currentState.InBuffer
		session.outBuffer = currentState.OutBuffer
		if index == 0 {
			session.states = nil
		} else {
			session.states = session.states[:index]
		}
	}
	return
}

func (session *Session) resetWrite() {
	session.mu.Lock()
	session.sendPcks = nil
	if session.outBuffer != nil {
		session.outBuffer.Reset()
	}
	session.mu.Unlock()
}

func (session *Session) resetRead() {
	if session.inBuffer != nil {
		session.inBuffer.Reset()
	}
}

// ResetBuffer empty in and out buffer and set read index to 0
func (session *Session) ResetBuffer() {
	session.Summary = nil
	session.resetWrite()
	session.resetRead()
}

func (session *Session) GetProperties() SessionProperties {
	return session.SessionProperties
}
func (session *Session) SetConnected() {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.Connected = true
}

func (session *Session) StartContext(ctx context.Context) chan struct{} {
	//session.oldCtx = session.ctx
	//session.ctx = ctx
	done := make(chan struct{})
	ended := make(chan struct{})
	session.mu.Lock()
	if session.watchers == nil {
		session.watchers = make(map[chan struct{}]chan struct{})
	}
	session.watchers[done] = ended
	session.mu.Unlock()
	//session.doneContext = append(session.doneContext, done)
	go func(idone chan struct{}, mu *sync.Mutex) {
		defer close(ended)
		var err error
		mu.Lock()
		tracer := session.tracer
		mu.Unlock()
		select {
		case <-idone:
			return
		case <-ctx.Done():
			select {
			case <-done:
				return
			default:
				mu.Lock()
				connected := session.Connected
				mu.Unlock()
				if connected {
					if err = session.BreakConnection(); err != nil {
						tracer.Print("Connection Break Error: ", err)
					}
				} else {
					err = session.WriteFinalPacket()
					if err != nil {
						tracer.Print("Write Final Packet With Error: ", err)
					}
					session.Disconnect()
				}
			}
		}
	}(done, &session.mu)
	return done
}

// EndContext ends the watcher started by StartContext. The watcher may have sent a break that the server did not see
// before it completed the call. The server answers such a break on its own, so the answer is read here: otherwise the
// next call on the connection takes it for its own and fails with ORA-01013.
func (session *Session) EndContext(done chan struct{}) {
	if done != nil {
		close(done)
		session.mu.Lock()
		ended := session.watchers[done]
		delete(session.watchers, done)
		session.mu.Unlock()
		if ended != nil {
			<-ended
		}
		session.mu.Lock()
		pending := session.breakPending && session.reader != nil && (session.conn != nil || session.sslConn != nil)
		session.mu.Unlock()
		if pending {
			if err := session.readBreakAnswer(); err != nil {
				session.tracer.Print("Read Break Answer With Error: ", err)
				session.Disconnect()
			}
		}
	}
}

func (session *Session) initRead() error {
	var err error
	timeout := time.Time{}
	if session.Context.connConfig.Timeout > 0 {
		timeout = time.Now().Add(session.Context.connConfig.Timeout)
	}
	// if deadline, ok := session.ctx.Deadline(); ok && !session.IsBreak() {
	// 	timeout = deadline
	// }
	if session.sslConn != nil {
		err = session.sslConn.SetReadDeadline(timeout)
	} else if session.conn != nil {
		err = session.conn.SetReadDeadline(timeout)
	} else {
		return errors.New("attempt to set timeout on closed connection")
	}
	return err
}

func (session *Session) initWrite() error {
	var err error
	timeout := time.Time{}
	if session.Context.connConfig.Timeout > 0 {
		timeout = time.Now().Add(session.Context.connConfig.Timeout)
	}
	// if deadline, ok := session.ctx.Deadline(); ok && !session.IsBreak() {
	// 	timeout = deadline
	// }
	if session.sslConn != nil {
		err = session.sslConn.SetWriteDeadline(timeout)
	} else if session.conn != nil {
		err = session.conn.SetWriteDeadline(timeout)
	} else {
		return errors.New("attempt to set timeout on closed connection")
	}
	return err
}

// LoadSSLData load data required for SSL connection like certificate, private keys and
// certificate requests
func (session *Session) LoadSSLData(certs, keys, certRequests [][]byte) error {
	for _, temp := range certs {
		cert, err := x509.ParseCertificate(temp)
		if err != nil {
			return err
		}
		session.SSL.Certificates = append(session.SSL.Certificates, cert)
		for _, temp2 := range keys {
			key, err := x509.ParsePKCS1PrivateKey(temp2)
			if err != nil {
				return err
			}
			if key.PublicKey.Equal(cert.PublicKey) {
				certPem := pem.EncodeToMemory(&pem.Block{
					Type:  "CERTIFICATE",
					Bytes: temp,
				})
				keyPem := pem.EncodeToMemory(&pem.Block{
					Type:  "RSA PRIVATE KEY",
					Bytes: x509.MarshalPKCS1PrivateKey(key),
				})
				tlsCert, err := tls.X509KeyPair(certPem, keyPem)
				if err != nil {
					return err
				}
				session.SSL.tlsCertificates = append(session.SSL.tlsCertificates, tlsCert)
			}
		}
	}
	for _, temp := range certRequests {
		cert, err := x509.ParseCertificateRequest(temp)
		if err != nil {
			return err
		}
		session.SSL.CertificateRequest = append(session.SSL.CertificateRequest, cert)
	}
	return nil
}

// negotiate it is a step in SSL communication in which tcp connection is
// used to create sslConn object
func (session *Session) negotiate() {
	connOption := session.Context.connConfig
	host := connOption.GetActiveServer(false)

	if tlsConfig := connOption.TLSConfig; tlsConfig != nil {
		// clone: TLSConfig is shared by all connections of the connector
		tlsConfig = tlsConfig.Clone()
		tlsConfig.ServerName = host.TLSHostName()
		sslConn := tls.Client(session.conn, tlsConfig)
		session.mu.Lock()
		session.sslConn = sslConn
		session.mu.Unlock()
		return
	}

	if session.SSL.roots == nil && len(session.SSL.Certificates) > 0 {
		session.SSL.roots = x509.NewCertPool()
		for _, cert := range session.SSL.Certificates {
			session.SSL.roots.AddCert(cert)
		}
	}
	config := &tls.Config{
		ServerName: host.TLSHostName(),
	}
	if len(session.SSL.tlsCertificates) > 0 {
		config.Certificates = session.SSL.tlsCertificates
	}
	if session.SSL.roots != nil {
		config.RootCAs = session.SSL.roots
	}
	if !connOption.SSLVerify {
		config.InsecureSkipVerify = true
	}
	sslConn := tls.Client(session.conn, config)
	session.mu.Lock()
	session.sslConn = sslConn
	session.mu.Unlock()
}

func (session *Session) ResetBreak() {
	session.mu.Lock()
	session.breakConn = false
	session.mu.Unlock()
}

// IsBreak tell if the connection break elicit
func (session *Session) IsBreak() bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.breakConn
}

// func (session *Session) resetConnection() (PacketInterface, error) {
// 	temp, err := session.readPacket()
// 	if err != nil {
// 		return nil, err
// 	}
// 	if pck, ok := temp.(*MarkerPacket); ok {
// 		switch pck.markerType {
// 		case 0:
// 			session.breakConn = true
// 		case 1:
// 			if pck.markerData == 2 {
// 				session.resetConn = true
// 			} else {
// 				session.breakConn = true
// 			}
// 		default:
// 			return nil, errors.New("unknown marker type")
// 		}
// 	} else {
// 		return nil, errors.New("marker packet not received")
// 	}
// 	err = session.writePacket(newMarkerPacket(2, session.Context))
// 	if err != nil {
// 		return nil, err
// 	}
// 	for session.breakConn && !session.resetConn {
// 		temp, err = session.readPacket()
// 		if pck, ok := temp.(*MarkerPacket); ok {
// 			switch pck.markerType {
// 			case 0:
// 				session.breakConn = true
// 			case 1:
// 				if pck.markerData == 2 {
// 					session.resetConn = true
// 				} else {
// 					session.breakConn = true
// 				}
// 			default:
// 				return nil, errors.New("unknown marker type")
// 			}
// 		} else {
// 			return nil, errors.New("marker packet not received")
// 		}
// 	}
// 	session.ResetBuffer()
// 	if session.resetConn && session.Context.AdvancedService.HashAlgo != nil {
// 		err = session.Context.AdvancedService.HashAlgo.Init()
// 		if err != nil {
// 			return nil, err
// 		}
// 	}
// 	if session.resetConn && session.Context.AdvancedService.CryptAlgo != nil {
// 		err = session.Context.AdvancedService.CryptAlgo.Reset()
// 		if err != nil {
// 			return nil, err
// 		}
// 	}
// 	session.breakConn = false
// 	session.resetConn = false
// 	return session.readPacket()
// }

//func (session *Session) RestoreIndex() bool {
//	if session.index < session.breakIndex {
//		session.index = session.breakIndex
//		return true
//	}
//	return false
//}

// BreakConnection elicit connection break to cancel the current operation
func (session *Session) BreakConnection() error {
	session.tracer.Print("Break Connection")
	// Set before the break is sent: its answer can arrive before the send returns here.
	session.mu.Lock()
	session.breakPending = true
	session.mu.Unlock()
	var err error
	// first discard remaining bytes
	// if session.remainingBytes > 0 {
	// 	_, err = session.readPacket()
	// 	if err != nil {
	// 		return nil, err
	// 	}
	// }

	done := false
	if session.Context.NegotiatedOptions&0x400 > 0 {
		done, err = sendOOB(session.conn)
		if err != nil {
			return err
		}
	}
	if !done {
		err = session.writePacket(newMarkerPacket(marker_type_interrupt, session.Context))
		if err != nil {
			return err
		}
	}
	session.mu.Lock()
	session.breakConn = true
	session.mu.Unlock()
	return nil
	// return session.readPacket()
	// session.ResetBuffer()
	// if done {
	// 	err = session.writePacket(newMarkerPacket(2, session.Context))
	// 	if err != nil {
	// 		return nil, err
	// 	}
	// } else {
	//
	// }
	// ret := make([]PacketInterface, 0, 2)
	// var pck PacketInterface
	// pck, err = session.readPacket()
	// if err != nil {
	// 	return nil, err
	// }
	// ret = append(ret, pck)
	// for pck != nil && pck.getFlag()&0x20 > 0 {
	// 	pck, err = session.readPacket()
	// 	if err != nil {
	// 		return nil, err
	// 	}
	// 	ret = append(ret, pck)
	// }
}

// Connect perform network connection on address:port
// check if the client need to use SSL
// then send connect packet to the server and
// receive either accept, redirect or refuse packet
func (session *Session) Connect(ctx context.Context) error {
	connOption := session.Context.connConfig
	session.ResetBuffer()
	session.Disconnect()
	session.tracer.Print("Connect")
	var err error
	connected := false
	var host *configurations.ServerAddr
	loop := true
	dialer := connOption.Dialer
	if dialer == nil {
		dialer = &net.Dialer{}
		if session.Context.connConfig.ConnectTimeout > 0 {
			dialer = &net.Dialer{
				Timeout: session.Context.connConfig.ConnectTimeout,
			}
		} else {
			dialer = &net.Dialer{}
		}
	}
	// connOption.serverIndex = 0
	for loop {
		host = connOption.GetActiveServer(false)
		if host == nil {
			if err != nil {
				return err
			}
			return errors.New("no available servers to connect to")
		}
		addr := host.NetworkAddr()
		var conn net.Conn
		if len(session.Context.connConfig.UnixAddress) > 0 {
			conn, err = dialer.DialContext(ctx, "unix", session.Context.connConfig.UnixAddress)
		} else {
			conn, err = dialer.DialContext(ctx, "tcp", addr)
		}
		// publish conn under the mutex to avoid a data race with
		// Disconnect() which may be called concurrently by the
		// StartContext watchdog when the context is canceled during
		// connection establishment (#736)
		session.mu.Lock()
		session.conn = conn
		session.mu.Unlock()

		if err != nil {
			session.tracer.Printf("using: %s ..... [FAILED]", addr)
			host = connOption.GetActiveServer(true)
			if host == nil {
				break
			}
			continue
		}
		session.tracer.Printf("using: %s ..... [SUCCEED]", addr)
		connected = true
		loop = false
	}
	if !connected {
		return err
	}
	err = connOption.UpdateSSL(host)
	if err != nil {
		return err
	}
	if connOption.SSL {
		session.tracer.Print("Using SSL/TLS")
		session.negotiate()
		session.reader = bufio.NewReaderSize(session.sslConn, read_buffer_size)
	} else {
		session.reader = bufio.NewReaderSize(session.conn, read_buffer_size)
	}
	session.tracer.Print("Open :", connOption.ConnectionData())
	connectPacket := newConnectPacket(session.Context)
	err = session.writePacket(connectPacket)
	if err != nil {
		return err
	}
	if uint16(connectPacket.length) == connectPacket.dataOffset {
		session.PutBytes(connectPacket.buffer...)
		err = session.Write()
		if err != nil {
			return err
		}
	}
	pck, err := session.readPacket()
	if err != nil {
		return err
	}

	if acceptPacket, ok := pck.(*AcceptPacket); ok {
		session.mu.Lock()
		*session.Context = *acceptPacket.sessionCtx
		session.Context.handshakeComplete = true
		session.mu.Unlock()
		session.tracer.Print("Handshake Complete")
		return nil
	}
	if redirectPacket, ok := pck.(*RedirectPacket); ok {
		session.tracer.Print("Redirect")
		err = session.Context.connConfig.UpdateDatabaseInfoForRedirect(redirectPacket.redirectAddr, redirectPacket.reconnectData)
		if err != nil {
			return err
		}
		session.Context.connConfig.ResetServerIndex()
		session.Context.isRedirect = true
		return session.Connect(ctx)
	}
	if refusePacket, ok := pck.(*RefusePacket); ok {
		refusePacket.extractErrCode()
		var addr string
		var port int
		if host != nil {
			addr = host.Addr
			port = host.Port
		}
		session.tracer.Printf("connection to %s:%d refused with error: %s", addr, port, refusePacket.Err.Error())
		host = connOption.GetActiveServer(true)
		if host == nil {
			session.Disconnect()
			return refusePacket.Err
		}
		return session.Connect(ctx)
	}
	return errors.New("connection refused by the server due to unknown reason")
}

func (session *Session) WriteFinalPacket() error {
	data, err := newDataPacket(nil, session.Context, session.tracer, &session.mu, 0)
	if err != nil {
		return err
	}
	data.dataFlag = 0x40
	return session.writePacket(data)
}

// Disconnect close the network and release resources
func (session *Session) Disconnect() {
	session.mu.Lock()
	defer session.mu.Unlock()
	// session.ResetBuffer()
	if session.sslConn != nil {
		_ = session.sslConn.Close()
		session.sslConn = nil
	}
	if session.conn != nil {
		_ = session.conn.Close()
		session.conn = nil
	}
}

func (session *Session) WriteRPC(start, end bool) error {
	dataFlag := uint16(0)
	if start {
		dataFlag |= 0x1000
	}
	if end {
		dataFlag |= 0x800
	}
	outputBytes := session.outBuffer.Bytes()
	size := session.outBuffer.Len()
	if size == 0 {
		// send empty data packet
		pck, err := newDataPacket(nil, session.Context, session.tracer, &session.mu, dataFlag)
		if err != nil {
			return err
		}
		return session.writePacket(pck)
		// return errors.New("the output buffer is empty")
	}

	segmentLen := int(session.Context.SessionDataUnit - 64)
	offset := 0
	if size > segmentLen {
		segment := make([]byte, segmentLen)
		for size > segmentLen {
			copy(segment, outputBytes[offset:offset+segmentLen])
			pck, err := newDataPacket(segment, session.Context, session.tracer, &session.mu, dataFlag)
			if err != nil {
				return err
			}
			err = session.writePacket(pck)
			if err != nil {
				session.outBuffer.Reset()
				return err
			}
			size -= segmentLen
			offset += segmentLen
		}
	}
	if size != 0 {
		pck, err := newDataPacket(outputBytes[offset:], session.Context, session.tracer, &session.mu, dataFlag)
		if err != nil {
			return err
		}
		err = session.writePacket(pck)
		if err != nil {
			session.outBuffer.Reset()
			return err
		}
	}
	return nil
}

// Write send data store in output buffer through network
//
// if data bigger than fSessionDataUnit it should be divided into
// segment and each segment sent in data packet
func (session *Session) Write() error {
	return session.WriteRPC(false, false)
}

// maxBreakResets bounds the reset markers answered while recovering from a break.
const maxBreakResets = 8

// sendReset sends a reset marker and resets the negotiated data integrity and encryption state.
func (session *Session) sendReset() error {
	session.resetWrite()
	err := session.writePacket(newMarkerPacket(marker_type_reset, session.Context))
	if err != nil {
		return err
	}
	if session.Context.nego != nil {
		err = session.Context.nego.Reset()
		if err != nil {
			return err
		}
	}
	return nil
}

// readBreakAnswer reads the marker and the ORA-01013 response to a break sent after the call was complete.
func (session *Session) readBreakAnswer() error {
	pck, err := session.readPacket()
	if err != nil {
		return err
	}
	if _, ok := pck.(*MarkerPacket); !ok {
		return errors.New("break recovery: marker packet not received")
	}
	err = session.processMarker()
	session.resetRead()
	session.ResetBreak()
	return err
}

func (session *Session) processMarker() error {
	session.mu.Lock()
	session.breakPending = false
	session.mu.Unlock()
	err := session.sendReset()
	if err != nil {
		return err
	}
	// After a break sent by the client, the server can answer the client's reset
	// with another reset marker (array DML interrupted on 19c and later) and
	// sends the call's response only after that reset is answered too.
	for answered := 0; ; answered++ {
		var pck PacketInterface
		pck, err = session.readPacket()
		if err != nil {
			return err
		}
		marker, ok := pck.(*MarkerPacket)
		if !ok || !session.IsBreak() {
			break
		}
		if marker.markerType != marker_type_reset || answered == maxBreakResets {
			return fmt.Errorf("break recovery: received marker type %d after sending %d resets", marker.markerType, answered+1)
		}
		err = session.sendReset()
		if err != nil {
			return err
		}
	}
	// receive all packet until you get marker
	// var pck PacketInterface = nil
	// for pck == nil || pck.getPacketType() != MARKER {
	//
	// 	if session.isFinalPacketRead {
	// 		break
	// 	}
	// }

	// receive all marker packet
	//for pck != nil && pck.getPacketType() == MARKER /*&& !session.isFinalPacketRead*/ {
	//	pck, err = session.readPacket()
	//	if err != nil {
	//		return err
	//	}
	//}

	return nil
	// breakConn, resetConn := false, false

	// switch input.markerType {
	// case 0:
	// 	breakConn = true
	// case marker_type_break:
	// 	if input.markerData == 2 {
	// 		resetConn = true
	// 	} else {
	// 		breakConn = true
	// 	}
	// default:
	// 	return fmt.Errorf("unknown marker type: %d", input.markerType)
	// }
	// trials := 1
	// for breakConn && !resetConn {
	// 	if trials > 5 { return errors.New("connection break")}
	// 	pck, err := session.readPacket()
	// 	if err != nil {
	// 		return err
	// 	}
	// 	if mPck, ok := pck.(*MarkerPacket); ok {
	// 		switch mPck.markerType {
	// 		case 0:
	// 			breakConn = true
	// 		case marker_type_break:
	// 			if mPck.markerData == 2 {
	// 				resetConn = true
	// 			} else {
	// 				breakConn = true
	// 			}
	// 		default:
	// 			return fmt.Errorf("unknown marker type: %d", mPck.markerType)
	// 		}
	// 	}else {
	// 		return errors.New("connection break")
	// 	}
	// 	trials ++
	// }
}

// Read numBytes of data from input buffer if requested data is larger
// than input buffer session will get the remaining from network stream
func (session *Session) read(numBytes int) ([]byte, error) {
	var err error
	var pck PacketInterface
	ret := make([]byte, numBytes)
	index := 0
	actualRead, err := session.inBuffer.Read(ret)
	if err != nil && err != io.EOF {
		return nil, err
	}
	numBytes -= actualRead
	index += actualRead
	for numBytes > 0 {
		// this mean we need to add more data in the buffer

		// if break connection send break message
		if session.IsBreak() {
			session.ResetBreak()
		}
		pck, err = session.readPacket()
		if err != nil {
			// if e, ok := err.(net.Error); ok && e.Timeout() {
			// 	var breakErr error
			// 	tracer.Print("Read Timeout")
			// 	pck, breakErr = session.BreakConnection()
			// 	if breakErr != nil {
			// 		// return nil, err
			// 		tracer.Print("Connection Break With Error: ", breakErr)
			// 		return nil, err
			// 	}
			// } else {
			// 	return nil, err
			// }
			return nil, err
		}

		// pck == nil means successful read data packet
		if pck == nil {
			actualRead, err = session.inBuffer.Read(ret[index:])
			numBytes -= actualRead
			index += actualRead
			continue
		}
		if _, ok := pck.(*MarkerPacket); ok {
			err = session.processMarker()
			if err != nil {
				return nil, err
			}
			return nil, ErrConnReset
		}

		return nil, fmt.Errorf("receive abnormal packet type %d instead of data packet", pck.getPacketType())
	}
	return ret, nil
}

// Write a packet to the network stream
func (session *Session) writePacket(pck PacketInterface) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.sendPcks = append(session.sendPcks, pck)
	tmp := pck.bytes()
	session.tracer.LogPacket("Write packet:", tmp)
	err := session.initWrite()
	if err != nil {
		return err
	}
	if session.sslConn != nil {
		_, err = session.sslConn.Write(tmp)
	} else if session.conn != nil {
		_, err = session.conn.Write(tmp)
	} else {
		return errors.New("attempt to write on closed connection")
	}
	return err
}

// HasError Check if the session has error or not
func (session *Session) HasError() bool {
	return session.Summary != nil && (session.Summary.RetCode != 0 && session.Summary.RetCode != 1403)
}

// GetError Return the error in form or OracleError
// Also passes an ORA-1403, which can be an end-of-fetch marker for a SELECT
// but also a real error indication when raised from a trigger PLSQL block.
func (session *Session) GetError() *OracleError {
	err := &OracleError{}
	if session.Summary != nil && session.Summary.RetCode != 0 {
		err.ErrCode = session.Summary.RetCode
		if session.StrConv != nil {
			err.ErrMsg = session.StrConv.Decode(session.Summary.ErrorMessage)
		} else {
			err.ErrMsg = string(session.Summary.ErrorMessage)
		}
		err.errPos = session.Summary.errorPos
	}
	return err
}

func (session *Session) readAll(size int) error {
	// session.mu.Lock()
	// defer session.mu.Unlock()
	index := 0
	tempBuffer := make([]byte, size)
	var err error
	var temp int
	session.remainingBytes = size
	for index < size {
		if session.conn == nil && session.sslConn == nil {
			return errors.New("closed connection")
		}
		err = session.initRead()
		if err != nil {
			return err
		}
		temp, err = session.reader.Read(tempBuffer[index:])
		if err != nil {
			if temp > 0 {
				session.remainingBytes -= temp
				index += temp
			}
			session.lastPacket.Write(tempBuffer[:index])
			return err
		}
		session.remainingBytes -= temp
		index += temp
	}
	session.lastPacket.Write(tempBuffer)
	return nil
}

// readPacketData
func (session *Session) readPacketData() error {
	var err error
	if session.remainingBytes > 0 {
		if session.lastPacket.Len() < 8 { // means break occur inside head
		}
		err = session.readAll(session.remainingBytes)
		if err != nil {
			return err
		}
		session.remainingBytes = 0
		return nil
	}
	session.lastPacket.Reset()
	err = session.readAll(8)
	if err != nil {
		// if remaining bytes = 8 means no data read so make it 0
		if session.remainingBytes == 8 {
			session.remainingBytes = 0
		}
		return err
	}
	head := session.lastPacket.Bytes()
	var length uint32
	// pckType := PacketType(head[4])
	// flag := head[5]

	if session.Context.handshakeComplete && session.Context.Version >= 315 {
		length = binary.BigEndian.Uint32(head)
	} else {
		length = uint32(binary.BigEndian.Uint16(head))
	}
	length -= 8
	err = session.readAll(int(length))
	if err != nil {
		return err
	}
	session.tracer.LogPacket("Read packet:", session.lastPacket.Bytes())
	return nil
}

// read a packet from network stream
func (session *Session) readPacket() (PacketInterface, error) {
	var err error
	err = session.readPacketData()
	if err != nil {
		return nil, err
	}
	packetData := session.lastPacket.Bytes()
	pckType := PacketType(packetData[4])
	flag := packetData[5]
	// session.isFinalPacketRead = flag&0x20 > 0
	// log.Printf("Response: %#v\n\n", packetData)
	switch pckType {
	case RESEND:
		if session.Context.connConfig.SSL && flag&8 != 0 {
			session.negotiate()
			session.reader = bufio.NewReaderSize(session.sslConn, read_buffer_size)
		}
		resend := func() error {
			session.mu.Lock()
			defer session.mu.Unlock()
			for _, pck := range session.sendPcks {
				err := session.initWrite()
				if err != nil {
					return err
				}
				if session.sslConn != nil {
					_, err = session.sslConn.Write(pck.bytes())
				} else if session.conn != nil {
					_, err = session.conn.Write(pck.bytes())
				} else {
					err = errors.New("attempt to write on closed connection")
				}
				if err != nil {
					return err
				}
			}
			return nil
		}
		err = resend()
		if err != nil {
			return nil, err
		}
		return session.readPacket()
	case ACCEPT:
		// packet constructors return nil on malformed input; without this
		// check the typed-nil interface passes the caller's type assertion
		// and panics on first field access
		acceptPck := newAcceptPacketFromData(packetData, session.Context.connConfig)
		if acceptPck == nil {
			return nil, fmt.Errorf("invalid accept packet received from server")
		}
		return acceptPck, nil
	case REFUSE:
		refusePck := newRefusePacketFromData(packetData)
		if refusePck == nil {
			return nil, fmt.Errorf("invalid refuse packet received from server")
		}
		return refusePck, nil
	case REDIRECT:
		pck := newRedirectPacketFromData(packetData)
		if pck == nil {
			return nil, fmt.Errorf("invalid redirect packet received from server")
		}
		dataLen := binary.BigEndian.Uint16(packetData[8:])
		var data string
		if uint16(pck.length) <= pck.dataOffset {
			err = session.readPacketData()
			packetData = session.lastPacket.Bytes()
			dataPck, err := newDataPacketFromData(packetData, session.Context, session.tracer, &session.mu)
			if err != nil {
				return nil, err
			}
			data = string(dataPck.buffer)
		} else {
			data = string(packetData[10 : 10+dataLen])
		}
		// fmt.Println("data returned: ", data)
		length := strings.Index(data, "\x00")
		if pck.flag&2 != 0 && length > 0 {
			pck.redirectAddr = data[:length]
			pck.reconnectData = data[length:]
		} else {
			pck.redirectAddr = data
		}
		return pck, nil
	case DATA:
		dataPck, err := newDataPacketFromData(packetData, session.Context, session.tracer, &session.mu)
		if dataPck != nil {
			if session.Context.connConfig.SSL && (dataPck.dataFlag&0x8000 > 0 || dataPck.flag&0x80 > 0) {
				session.negotiate()
				session.reader = bufio.NewReaderSize(session.sslConn, read_buffer_size)
			}
			if dataPck.dataFlag == 0x40 {
				// close connection
				session.Disconnect()
				return nil, driver.ErrBadConn
			}
			_, err = session.inBuffer.Write(dataPck.buffer)
		}
		return nil, err
	case MARKER:
		markerPck := newMarkerPacketFromData(packetData, session.Context)
		if markerPck == nil {
			return nil, fmt.Errorf("invalid marker packet received from server")
		}
		return markerPck, nil
	default:
		// fmt.Printf("Packet Data: %#v\n", packetData)
		return nil, fmt.Errorf("unsupported packet type: %d", pckType)
	}
}
