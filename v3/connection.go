package go_ora

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sijms/go-ora/v3/aq"
	"github.com/sijms/go-ora/v3/configurations"
	"github.com/sijms/go-ora/v3/lazy_init"
	"github.com/sijms/go-ora/v3/parameter_coder"
	"github.com/sijms/go-ora/v3/trace"
	"github.com/sijms/go-ora/v3/types"

	"github.com/sijms/go-ora/v3/advanced_nego"
	"github.com/sijms/go-ora/v3/converters"
	"github.com/sijms/go-ora/v3/network"
)

type ConnectionState int

const (
	Closed ConnectionState = 0
	Opened ConnectionState = 1
)

type LogonMode int

const (
	NoNewPass   LogonMode = 0x1
	SysDba      LogonMode = 0x20
	SysOper     LogonMode = 0x40
	SysAsm      LogonMode = 0x00400000
	SysBackup   LogonMode = 0x01000000
	SysDg       LogonMode = 0x02000000
	SysKm       LogonMode = 0x04000000
	SysRac      LogonMode = 0x08000000
	UserAndPass LogonMode = 0x100
	WithNewPass LogonMode = 0x2
	PROXY       LogonMode = 0x400
)

// from GODROR
const wrapResultset = "--WRAP-RESULTSET--"

// const createQueue = "--CREATE-QUEUE--"
const createLob = "--CREATE-LOB-STREAM--"
const connRef = "--GET-CONNECTION-REF--"

// Querier is the QueryContext of sql.Conn.
type Querier interface {
	QueryContext(context.Context, string, ...interface{}) (*sql.Rows, error)
}

//type Executer interface {
//	ExecContext(context.Context, string, ...interface{}) (sql.Result, error)
//}

// ///

type NLSData struct {
	Calender        string `db:"p_nls_calendar,,40,out"`
	Comp            string `db:"p_nls_comp,,40,out"`
	Language        string
	LengthSemantics string `db:"p_nls_length_semantics,,40,out"`
	NCharConvExcep  string `db:"p_nls_nchar_conv_excep,,40,out"`
	NCharConvImp    string
	DateLang        string `db:"p_nls_date_lang,,40,out"`
	Sort            string `db:"p_nls_sort,,40,out"`
	Currency        string `db:"p_nls_currency,,40,out"`
	DateFormat      string `db:"p_nls_date_format,,40,out"`
	TimeFormat      string
	IsoCurrency     string `db:"p_nls_iso_currency,,40,out"`
	NumericChars    string `db:"p_nls_numeric_chars,,40,out"`
	DualCurrency    string `db:"p_nls_dual_currency,,40,out"`
	UnionCurrency   string
	Timestamp       string `db:"p_nls_timestamp,,48,out"`
	TimestampTZ     string `db:"p_nls_timestamp_tz,,56,out"`
	TTimezoneFormat string
	NTimezoneFormat string
	Territory       string
	Charset         string
}
type Connection struct {
	State             ConnectionState
	LogonMode         LogonMode
	autoCommit        bool
	inTransaction     bool
	tracer            trace.Tracer
	connOption        *configurations.ConnectionConfig
	session           *network.Session
	tcpNego           *TCPNego
	dataNego          *DataTypeNego
	authObject        *AuthObject
	SessionProperties map[string]string
	dBVersion         *DBVersion
	sessionID         int
	serialID          int
	transactionID     []byte
	sStrConv          converters.IStringConverter
	nStrConv          converters.IStringConverter
	cStrConv          converters.IStringConverter
	NLSData           NLSData
	goTypeCoder       map[reflect.Type]parameter_coder.OracleParameterCoder
	oracleTypeCoder   map[uint16]parameter_coder.OracleParameterCoder
	nameTypeCoder     map[string]parameter_coder.OracleParameterCoder
	//typeDecoder       map[uint16]type_coder.OracleTypeDecoder
	cusTyp map[string]types.Object
	maxLen struct {
		varchar   int64
		nvarchar  int64
		raw       int64
		number    int64
		date      int64
		timestamp int64
	}
	bad                      bool
	dbTimeZone               *time.Location // equivalent to database timezone used for timestamp with local timezone
	dbServerTimeZone         *time.Location // equivalent to timezone of the server carry the database
	dbServerTimeZoneExplicit *time.Location
	temporaryLocs            []types.Locator
	token                    []byte
	tokenPrivateKey          []byte
	connectionCookie         *ConnectionCookie
	newKey                   []byte
}

type ConnectionProperties struct {
	cusTyp map[string]types.Object
	maxLen struct {
		varchar   int
		nvarchar  int
		raw       int
		number    int
		date      int
		timestamp int
	}
	dbTimeZone               *time.Location // equivalent to database timezone used for timestamp with local timezone
	dbServerTimeZone         *time.Location // equivalent to timezone of the server carry the database
	dbServerTimeZoneExplicit *time.Location
}
type OracleConnector struct {
	drv           *OracleDriver
	connectString string
	config        *configurations.ConnectionConfig
	dialer        configurations.DialerContext
	tlsConfig     *tls.Config
	kerberos      configurations.KerberosAuthInterface
	wallet        *configurations.Wallet
}

func NewConnector(connString string) driver.Connector {
	return &OracleConnector{connectString: connString, drv: NewDriver()}
}

// NewConnectorWithConfig creates a connector from a ConnectionConfig rather
// than from a connection string, so settings that would otherwise have to be
// spliced into a URL can be set as fields. The common case is credentials: a
// password set on the config never needs to exist inside a connection string,
// which is useful where that string may be logged or formatted into an error.
//
// RegisterConnConfig also takes a ConnectionConfig, but assigns it to the
// package level driver, so every pool in the process shares it and the last
// caller wins. This keeps the config on the connector, which lets one process
// open several databases with different configurations.
func NewConnectorWithConfig(config *configurations.ConnectionConfig) driver.Connector {
	return &OracleConnector{config: config, drv: NewDriver()}
}

func (driver *OracleDriver) OpenConnector(connString string) (driver.Connector, error) {
	// create hash from connection string
	return &OracleConnector{drv: driver, connectString: connString}, nil
}

func (connector *OracleConnector) Connect(ctx context.Context) (driver.Conn, error) {
	// A config supplied to this connector takes precedence over the driver
	// wide one from RegisterConnConfig. NewConnection ignores the config when
	// connectString is set, which is what NewConnector produces.
	config := connector.drv.connOption
	if connector.config != nil {
		config = connector.config
	}
	conn, err := NewConnection(connector.connectString, config)
	if err != nil {
		return nil, err
	}
	conn.buildParameterCoderMap(connector.drv)
	//conn.cusTyp = connector.drv.cusTyp
	//"TCP negotiation for character set updates fails when multiple database connections
	// with varying encodings coexist in the same process,
	// due to the cloning of the character converter."
	// eg. Chinese GBK and UTF8
	// if connector.drv.sStrConv != nil {
	// 	conn.sStrConv = connector.drv.sStrConv.Clone()
	// }
	// if connector.drv.nStrConv != nil {
	// 	conn.nStrConv = connector.drv.nStrConv.Clone()
	// }
	if conn.connOption.Dialer == nil {
		conn.connOption.Dialer = connector.dialer
	}
	if conn.connOption.TLSConfig == nil {
		conn.connOption.TLSConfig = connector.tlsConfig
	}
	if conn.connOption.Kerberos == nil {
		conn.connOption.Kerberos = connector.kerberos
	}
	if conn.connOption.Wallet == nil && connector.wallet != nil {
		conn.connOption.Wallet = connector.wallet
	}
	err = conn.OpenWithContext(ctx)
	if err != nil {
		return nil, err
	}
	err = connector.drv.initFromConn(conn)
	if err != nil {
		return nil, err
	}
	return conn, nil
}

func (connector *OracleConnector) Driver() driver.Driver {
	return connector.drv
}

func (connector *OracleConnector) Dialer(dialer configurations.DialerContext) {
	connector.dialer = dialer
}

func (connector *OracleConnector) WithTLSConfig(config *tls.Config) {
	connector.tlsConfig = config
}

func (connector *OracleConnector) WithWallet(reader io.Reader) error {
	wallet, err := configurations.NewWalletFromReader(reader)
	if err != nil {
		return err
	}
	connector.wallet = wallet
	return nil
}

// WithKerberosAuth sets the Kerberos authenticator to be used by this connector. It does not enable the Kerberos; set AUTH TYPE to KERBEROS to do so.
func (connector *OracleConnector) WithKerberosAuth(auth configurations.KerberosAuthInterface) {
	connector.kerberos = auth
}

// Open return a new open connection
func (driver *OracleDriver) Open(name string) (driver.Conn, error) {
	conn, err := NewConnection(name, driver.connOption)
	if err != nil {
		return nil, err
	}
	conn.buildParameterCoderMap(driver)
	conn.cusTyp = driver.cusTyp
	err = conn.Open()
	if err != nil {
		return nil, err
	}
	err = driver.initFromConn(conn)
	if err != nil {
		return nil, err
	}
	return conn, nil
}

func (conn *Connection) buildParameterCoderMap(drv *OracleDriver) {
	conn.goTypeCoder = drv.goTypeCoder
	conn.nameTypeCoder = drv.nameTypeCoder
	conn.oracleTypeCoder = drv.oracleTypeCoder
	//conn.oracleTypeCoder = make(map[uint16]parameter_coder.OracleParameterCoder)
	//for name, value := range drv.oracleTypeCoder {
	//	rValue := reflect.ValueOf(value)
	//	newValue := reflect.New(rValue.Elem().Type()).Interface()
	//	if temp, ok := newValue.(parameter_coder.OracleParameterCoder); ok {
	//		conn.oracleTypeCoder[name] = temp
	//	}
	//}
	//conn.goTypeCoder = make(map[reflect.Type]parameter_coder.OracleParameterCoder)
	//for key, value := range drv.goTypeCoder {
	//	rValue := reflect.ValueOf(value)
	//	newValue := reflect.New(rValue.Elem().Type()).Interface()
	//	if temp, ok := newValue.(parameter_coder.OracleParameterCoder); ok {
	//		conn.goTypeCoder[key] = temp
	//	}
	//}
	//conn.nameTypeCoder = make(map[string]parameter_coder.OracleParameterCoder)
	//for key, value := range drv.nameTypeCoder {
	//	rValue := reflect.ValueOf(value)
	//	newValue := reflect.New(rValue.Elem().Type()).Interface()
	//	if temp, ok := newValue.(parameter_coder.OracleParameterCoder); ok {
	//		conn.nameTypeCoder[key] = temp
	//	}
	//}

	//conn.typeDecoder = make(map[uint16]type_coder.OracleTypeDecoder)
	//for name, value := range drv.typeDecoder {
	//	rValue := reflect.ValueOf(value)
	//	newValue := reflect.New(rValue.Elem().Type()).Interface()
	//	if temp, ok := newValue.(type_coder.OracleTypeDecoder); ok {
	//		conn.typeDecoder[name] = temp
	//	}
	//}
}

// GetNLS return NLS properties of the connection.
// this function is left from v1. but v2 is using another method
func (conn *Connection) GetNLS() (*NLSData, error) {
	// we read from sys.nls_session_parameters ONCE
	cmdText := `
	BEGIN
		SELECT 
			MAX(CASE WHEN PARAMETER='NLS_CALENDAR' THEN VALUE END) AS NLS_CALENDAR,
			MAX(CASE WHEN PARAMETER='NLS_COMP' THEN VALUE END) AS NLS_COMP,
			MAX(CASE WHEN PARAMETER='NLS_LENGTH_SEMANTICS' THEN VALUE END) AS NLS_LENGTH_SEMANTICS,
			MAX(CASE WHEN PARAMETER='NLS_NCHAR_CONV_EXCP' THEN VALUE END) AS NLS_NCHAR_CONV_EXCP,
			MAX(CASE WHEN PARAMETER='NLS_DATE_LANGUAGE' THEN VALUE END) AS NLS_DATE_LANGUAGE,
			MAX(CASE WHEN PARAMETER='NLS_SORT' THEN VALUE END) AS NLS_SORT,
			MAX(CASE WHEN PARAMETER='NLS_CURRENCY' THEN VALUE END) AS NLS_CURRENCY,
			MAX(CASE WHEN PARAMETER='NLS_DATE_FORMAT' THEN VALUE END) AS NLS_DATE_FORMAT,
			MAX(CASE WHEN PARAMETER='NLS_ISO_CURRENCY' THEN VALUE END) AS NLS_ISO_CURRENCY,
			MAX(CASE WHEN PARAMETER='NLS_NUMERIC_CHARACTERS' THEN VALUE END) AS NLS_NUMERIC_CHARACTERS,
			MAX(CASE WHEN PARAMETER='NLS_DUAL_CURRENCY' THEN VALUE END) AS NLS_DUAL_CURRENCY,
			MAX(CASE WHEN PARAMETER='NLS_TIMESTAMP_FORMAT' THEN VALUE END) AS NLS_TIMESTAMP_FORMAT,
			MAX(CASE WHEN PARAMETER='NLS_TIMESTAMP_TZ_FORMAT' THEN VALUE END) AS NLS_TIMESTAMP_TZ_FORMAT
			into :p_nls_calendar, :p_nls_comp, :p_nls_length_semantics, :p_nls_nchar_conv_excep, 
				:p_nls_date_lang, :p_nls_sort, :p_nls_currency, :p_nls_date_format, :p_nls_iso_currency,
				:p_nls_numeric_chars, :p_nls_dual_currency, :p_nls_timestamp, :p_nls_timestamp_tz
		FROM
			sys.nls_session_parameters
		;
	END;`
	stmt := NewStmt(cmdText, conn)
	defer func(stmt *Stmt) {
		_ = stmt.Close()
	}(stmt)
	_, err := stmt.Exec([]driver.Value{&conn.NLSData})
	if err != nil {
		return nil, err
	}

	// fmt.Println(stmt.Pars)

	// if len(stmt.Pars) >= 10 {
	//	conn.NLSData.Calender = conn.sStrConv.Decode(stmt.Pars[0].BValue)
	//	conn.NLSData.Comp = conn.sStrConv.Decode(stmt.Pars[1].BValue)
	//	conn.NLSData.LengthSemantics = conn.sStrConv.Decode(stmt.Pars[2].BValue)
	//	conn.NLSData.NCharConvExcep = conn.sStrConv.Decode(stmt.Pars[3].BValue)
	//	conn.NLSData.DateLang = conn.sStrConv.Decode(stmt.Pars[4].BValue)
	//	conn.NLSData.Sort = conn.sStrConv.Decode(stmt.Pars[5].BValue)
	//	conn.NLSData.Currency = conn.sStrConv.Decode(stmt.Pars[6].BValue)
	//	conn.NLSData.DateFormat = conn.sStrConv.Decode(stmt.Pars[7].BValue)
	//	conn.NLSData.IsoCurrency = conn.sStrConv.Decode(stmt.Pars[8].BValue)
	//	conn.NLSData.NumericChars = conn.sStrConv.Decode(stmt.Pars[9].BValue)
	//	conn.NLSData.DualCurrency = conn.sStrConv.Decode(stmt.Pars[10].BValue)
	//	conn.NLSData.Timestamp = conn.sStrConv.Decode(stmt.Pars[11].BValue)
	//	conn.NLSData.TimestampTZ = conn.sStrConv.Decode(stmt.Pars[12].BValue)
	// }

	/*
		for _, par := range stmt.Pars {
			if par.Name == "p_nls_calendar" {
				conn.NLSData.Calender = conn.strConv.Decode(par.BValue)
			} else if par.Name == "p_nls_comp" {
				conn.NLSData.Comp = conn.strConv.Decode(par.BValue)
			} else if par.Name == "p_nls_length_semantics" {
				conn.NLSData.LengthSemantics = conn.strConv.Decode(par.BValue)
			} else if par.Name == "p_nls_nchar_conv_excep" {
				conn.NLSData.NCharConvExcep = conn.strConv.Decode(par.BValue)
			} else if par.Name == "p_nls_date_lang" {
				conn.NLSData.DateLang = conn.strConv.Decode(par.BValue)
			} else if par.Name == "p_nls_sort" {
				conn.NLSData.Sort = conn.strConv.Decode(par.BValue)
			} else if par.Name == "p_nls_currency" {
				conn.NLSData.Currency = conn.strConv.Decode(par.BValue)
			} else if par.Name == "p_nls_date_format" {
				conn.NLSData.DateFormat = conn.strConv.Decode(par.BValue)
			} else if par.Name == "p_nls_iso_currency" {
				conn.NLSData.IsoCurrency = conn.strConv.Decode(par.BValue)
			} else if par.Name == "p_nls_numeric_chars" {
				conn.NLSData.NumericChars = conn.strConv.Decode(par.BValue)
			} else if par.Name == "p_nls_dual_currency" {
				conn.NLSData.DualCurrency = conn.strConv.Decode(par.BValue)
			} else if par.Name == "p_nls_timestamp" {
				conn.NLSData.Timestamp = conn.strConv.Decode(par.BValue)
			} else if par.Name == "p_nls_timestamp_tz" {
				conn.NLSData.TimestampTZ = conn.strConv.Decode(par.BValue)
			}
		}
	*/

	return &conn.NLSData, nil
}

// Prepare take a query string and create a stmt object
func (conn *Connection) Prepare(query string) (driver.Stmt, error) {
	conn.tracer.Print("Prepare\n", query)
	return NewStmt(query, conn), nil
}

// Ping test if connection is online
func (conn *Connection) Ping(ctx context.Context) error {
	conn.tracer.Print("Ping")
	conn.session.ResetBuffer()
	done := conn.session.StartContext(ctx)
	defer conn.session.EndContext(done)
	return (&simpleObject{
		connection:  conn,
		operationID: 0x93,
		data:        nil,
	}).exec()
}

func (conn *Connection) GetMaxStringLength() int64 {
	if conn.maxLen.varchar == 0 {
		return 0x7FFF
	}
	return conn.maxLen.varchar
}
func (conn *Connection) GetMaxRawLength() int64 {
	if conn.maxLen.raw == 0 {
		return 0x7FFF
	}
	return conn.maxLen.raw
}
func (conn *Connection) getDefaultCharsetID() int {

	//if conn.cStrConv != nil {
	//	return conn.cStrConv.GetLangID()
	//}
	return conn.tcpNego.ServerCharset
}
func (conn *Connection) GetDefaultStringCoder() (converters.IStringConverter, error) {
	return conn.GetStringCoder(conn.getDefaultCharsetID(), 1)
}

func (conn *Connection) GetStringCoder(charsetID, charsetForm int) (converters.IStringConverter, error) {
	errStringCoder := fmt.Errorf("server requested charset id: %d which is not supported by the driver", charsetID)
	if charsetID == 0 {
		if charsetForm == 1 {
			if conn.cStrConv != nil {
				return conn.cStrConv, nil
			}
			if conn.sStrConv != nil {
				return conn.sStrConv, nil
			}
		} else {
			if conn.nStrConv != nil {
				return conn.nStrConv, nil
			}
		}
		return nil, errStringCoder
	}
	if conn.cStrConv != nil && charsetID == conn.cStrConv.GetLangID() {
		return conn.cStrConv, nil
	}
	if conn.sStrConv != nil && charsetID == conn.sStrConv.GetLangID() {
		if conn.cStrConv != nil {
			return conn.cStrConv, nil
		}
		return conn.sStrConv, nil
	}

	if conn.nStrConv != nil && charsetID == conn.nStrConv.GetLangID() {
		return conn.nStrConv, nil
	}
	//return conn.sStrConv, nil
	temp := converters.NewStringConverter(charsetID)
	if temp == nil {
		return nil, errStringCoder
	}
	return temp, nil
}

func (conn *Connection) GetServerStringCoder() converters.IStringConverter {
	return conn.sStrConv
}
func (conn *Connection) GetServerNStringCoder() converters.IStringConverter {
	return conn.nStrConv
}
func (conn *Connection) Logoff() error {
	conn.tracer.Print("Logoff")
	session := conn.session
	session.ResetBuffer()
	// session.PutBytes(0x11, 0x87, 0, 0, 0, 0x2, 0x1, 0x11, 0x1, 0, 0, 0, 0x1, 0, 0, 0, 0, 0, 0x1, 0, 0, 0, 0, 0,
	//	3, 9, 0)
	//session.PutBytes(3, 9, 0)
	session.PutTTCFunc(3, 9)
	err := session.Write()
	if err != nil {
		return err
	}
	return conn.read()
	// loop := true
	// for loop {
	//	msg, err := session.GetByte()
	//	if err != nil {
	//		return err
	//	}
	//	err = conn.processTCCResponse(msg)
	//	if err != nil {
	//		return err
	//	}
	//	if msg == 4 || msg == 9 {
	//		loop = false
	//	}
	// }
	// return nil
}

func (conn *Connection) read() error {
	loop := true
	session := conn.session
	for loop {
		msg, err := session.GetByte()
		if err != nil {
			return err
		}
		err = conn.ProcessTCCResponse(msg)
		if err != nil {
			return err
		}
		if msg == 4 || msg == 9 {
			loop = false
		}
	}
	return nil
}

// Open the connection = bring it online
func (conn *Connection) Open() error {
	return conn.OpenWithContext(context.Background())
}

// func (conn *Connection) restore() error {
//	tracer := conn.tracer
//	failOver := conn.connOption.Failover
//	var err error
//	for trial := 0; trial < failOver; trial++ {
//		tracer.Print("reconnect trial #", trial+1)
//		err = conn.Open()
//		if err != nil {
//			tracer.Print("Error: ", err)
//			continue
//		}
//		break
//	}
//	return err
// }

// OpenWithContext open the connection with timeout context
func (conn *Connection) OpenWithContext(ctx context.Context) error {
	if len(conn.connOption.TraceDir) > 0 {
		if err := os.MkdirAll(conn.connOption.TraceDir, os.ModePerm); err == nil {
			now := time.Now()
			traceFileName := fmt.Sprintf("%s/trace_%d_%02d_%02d_%02d_%02d_%02d_%d.log", conn.connOption.TraceDir,
				now.Year(), now.Month(), now.Day(), now.Hour(), now.Minute(), now.Second(),
				now.Nanosecond())
			if tr, err := os.Create(traceFileName); err == nil {
				conn.tracer = trace.NewTraceWriter(tr)
			}
		}
	} else {
		if len(conn.connOption.TraceFilePath) > 0 {
			tf, err := os.Create(conn.connOption.TraceFilePath)
			if err != nil {
				//noinspection GoErrorStringFormat
				return fmt.Errorf("Can't open trace file: %w", err)
			}
			conn.tracer = trace.NewTraceWriter(tf)
		} else {
			conn.tracer = trace.NilTracer()
		}
	}
	tracer := conn.tracer
	switch conn.connOption.DBAPrivilege {
	case configurations.SYSDBA:
		conn.LogonMode |= SysDba
	case configurations.SYSOPER:
		conn.LogonMode |= SysOper
	case configurations.SYSASM:
		conn.LogonMode |= SysAsm
	case configurations.SYSBACKUP:
		conn.LogonMode |= SysBackup
	case configurations.SYSDG:
		conn.LogonMode |= SysDg
	case configurations.SYSKM:
		conn.LogonMode |= SysKm
	case configurations.SYSRAC:
		conn.LogonMode |= SysRac
	default:
		conn.LogonMode = 0
	}
	conn.connOption.ResetServerIndex()
	conn.session = network.NewSession(conn.connOption, conn.tracer)
	W := conn.connOption.Wallet
	if conn.connOption.SSL && W != nil {
		err := conn.session.LoadSSLData(W.Certificates, W.PrivateKeys, W.CertificateRequests)
		if err != nil {
			return err
		}
	}
	session := conn.session
	// start check for context
	done := session.StartContext(ctx)
	defer session.EndContext(done)
	err := session.Connect(ctx)
	if err != nil {
		return err
	}
	// advanced negotiation
	var ano *advanced_nego.AdvNego = nil
	if session.Context.ACFL0&1 != 0 && session.Context.ACFL0&4 == 0 && session.Context.ACFL1&8 == 0 {
		tracer.Print("Advance Negotiation")
		ano, err = advanced_nego.NewAdvNego(session, conn.tracer, conn.connOption)
		if err != nil {
			return err
		}
		err = ano.Write()
		if err != nil {
			return err
		}
		err = ano.Read()
		if err != nil {
			return err
		}
		err = ano.StartServices()
		if err != nil {
			return err
		}
	}
	conn.session.Context.SetAdvancedNegotiator(ano)
	// if fast login enabled this means new features are available
	if conn.session.Context.FastAuthEnabled {
		session.UseBigClrChunks = true
		session.ClrChunkSize = 0x7FFF
		session.TTCVersion = 24
		session.HasFSAPCapability = true
	}
	if conn.isFastLoginEnabled() {
		tracer := conn.tracer
		tracer.Print("Fast Authentication is enabled")
		session.ResetBuffer()
		cookie := lookupCookie(conn)
		if cookie != nil {
			conn.connectionCookie = cookie
			tracer.Print("Using cookie-based optimization")
			conn.tcpNego = &TCPNego{
				conn:                  conn,
				ServerFlags:           cookie.ServerFlags,
				ServerCharset:         cookie.ServerCharset,
				ServerNCharset:        cookie.ServerNCharset,
				OracleVersion:         cookie.OracleVersion,
				ProtocolServerString:  cookie.ProtocolServerString,
				ServerCompileTimeCaps: cookie.ServerCompileTimeCaps,
				ServerRuntimeCaps:     cookie.ServerRuntimeCaps,
			}
			if conn.sStrConv == nil {
				conn.sStrConv = converters.NewStringConverter(cookie.ServerCharset)
			}
			if conn.nStrConv == nil {
				conn.nStrConv = converters.NewStringConverter(cookie.ServerNCharset)
			}
			session.StrConv = conn.sStrConv
			session.PutBytes(0x22, 1, 0, 0)
			session.PutBytes([]byte("OracleClientGo\x00")...)
			cookie.writeTTICookie(session)
			conn.dataNego = buildTypeNego(conn.tcpNego, conn)
			conn.dataNego.writeMessage()
		} else {
			tracer.Print("First connection optimization")
			session.PutBytes(0x22, 1, 0, 0)
			conn.tcpNego = &TCPNego{conn: conn, ServerFlags: 3, ServerCharset: 0x369, ServerNCharset: 0x7D0}
			conn.tcpNego.writeMessage()
			session.PutUint(conn.tcpNego.ServerCharset, 2, false, false)
			session.PutBytes(conn.tcpNego.ServerFlags)
			session.PutUint(conn.tcpNego.ServerNCharset, 2, false, false)
			session.PutBytes(session.TTCVersion)
			conn.dataNego = buildTypeNego(conn.tcpNego, conn)
			conn.dataNego.writeMessage()
		}
	} else {
		err = conn.protocolNegotiation()
		if err != nil {
			return err
		}
		err = conn.dataTypeNegotiation()
		if err != nil {
			return err
		}

	}

	err = conn.doAuth()
	if errors.Is(err, network.ErrConnReset) {
		if conn.isFastLoginEnabled() {
			err = conn.tcpNego.readMessage()
			if err != nil {
				return err
			}
			conn.dataNego = buildTypeNego(conn.tcpNego, conn)
			conn.dbTimeZone, err = conn.dataNego.read()
			if err != nil {
				return err
			}
		}
		err = conn.read()
	}
	if conn.connectionCookie != nil && (errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.EOF)) {
		// if cookie based remove cookie and reconnect
		tracer.Print("Bad connection")
		tracer.Print("Remove cookie with key: ", conn.connectionCookie.cookieKey)
		refuseCookie(conn)
		conn.connectionCookie = nil
		if conn.session != nil {
			conn.session.Disconnect()
		}
		tracer.Print("Reconnect")
		return conn.OpenWithContext(ctx)
	}
	if err != nil {
		return err
	}
	if ano != nil {
		externalAuth := len(conn.connOption.UserID) == 0 || len(conn.connOption.Password) == 0
		err = ano.SetKeyFolding(conn.newKey, externalAuth, conn.LogonMode&0x20 > 0 || conn.LogonMode&0x40 > 0)
		if err != nil {
			return err
		}
	}

	conn.State = Opened
	conn.session.ServerFlags = conn.tcpNego.ServerFlags
	if conn.connectionCookie == nil && conn.isFastLoginEnabled() && conn.tcpNego != nil {
		saveCookie(conn)
	}
	conn.dBVersion, err = GetDBVersion(conn.session)
	if err != nil {
		return err
	}
	conn.session.SetConnected()
	tracer.Print("Connected")
	tracer.Print("Database Version: ", conn.dBVersion.Text)
	sessionID, err := strconv.ParseUint(conn.SessionProperties["AUTH_SESSION_ID"], 10, 32)
	if err != nil {
		return err
	}
	conn.sessionID = int(sessionID)
	serialNum, err := strconv.ParseUint(conn.SessionProperties["AUTH_SERIAL_NUM"], 10, 32)
	if err != nil {
		return err
	}
	conn.serialID = int(serialNum)
	conn.connOption.InstanceName = conn.SessionProperties["AUTH_SC_INSTANCE_NAME"]
	// conn.connOption.Host = conn.SessionProperties["AUTH_SC_SERVER_HOST"]
	conn.connOption.ServiceName = conn.SessionProperties["AUTH_SC_SERVICE_NAME"]
	conn.connOption.DomainName = conn.SessionProperties["AUTH_SC_DB_DOMAIN"]
	conn.connOption.DBName = conn.SessionProperties["AUTH_SC_DBUNIQUE_NAME"]
	if len(conn.NLSData.Language) == 0 {
		_, err = conn.GetNLS()
		if err != nil {
			tracer.Print("Error getting NLS: ", err)
		}
	}
	conn.getDBServerTimeZone()
	return nil
}

func (conn *Connection) getDBServerTimeZone() {

	if conn.connOption.DatabaseInfo.Location != "" {
		loc, err := time.LoadLocation(conn.connOption.DatabaseInfo.Location)
		if err == nil {
			conn.dbServerTimeZone = loc
			return
		}
		conn.tracer.Printf("Unable to configure timezone from LOCATION parameter: %v", err)
	}

	if conn.dbServerTimeZoneExplicit != nil {
		conn.dbServerTimeZone = conn.dbServerTimeZoneExplicit
		return
	}

	var current time.Time
	err := conn.QueryRowContext(context.Background(), "SELECT SYSTIMESTAMP FROM DUAL", nil).Scan(&current)
	if err != nil {
		conn.dbServerTimeZone = time.UTC
	}
	conn.dbServerTimeZone = current.Location()
}

func (conn *Connection) getDBTimeZone() error {
	var result string
	err := conn.QueryRowContext(context.Background(), "SELECT DBTIMEZONE FROM DUAL", nil).Scan(&result)
	// var current time.Time
	// err := conn.QueryRowContext(context.Background(), "SELECT SYSTIMESTAMP FROM DUAL", nil).Scan(&current)
	if err != nil {
		return err
	}
	var tzHours, tzMin int
	_, err = fmt.Sscanf(result, "%03d:%02d", &tzHours, &tzMin)
	if err != nil {
		return err
	}
	conn.dbTimeZone = time.FixedZone(result, tzHours*60*60+tzMin*60)

	return nil
}

// Begin a transaction
func (conn *Connection) Begin() (driver.Tx, error) {
	conn.tracer.Print("Begin transaction")
	conn.autoCommit = false
	conn.inTransaction = true
	return &Transaction{conn: conn}, nil
}

func (conn *Connection) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if opts.ReadOnly {
		return nil, errors.New("readonly transaction is not supported")
	}
	if opts.Isolation != 0 {
		return nil, errors.New("only support default value for isolation")
	}
	conn.tracer.Print("Begin transaction with context")
	conn.autoCommit = false
	conn.inTransaction = true
	return &Transaction{conn: conn}, nil
}

// NewConnection create a new connection from databaseURL string or configuration
func NewConnection(databaseUrl string, config *configurations.ConnectionConfig) (*Connection, error) {
	var err error
	if len(databaseUrl) > 0 {
		config, err = ParseConfig(databaseUrl)
		if err != nil {
			return nil, err
		}
	} else {
		if config == nil {
			return nil, errors.New("database url or configuration is required")
		}
	}
	var token, tokenPrivateKey []byte
	if len(config.TokenFile) > 0 {
		token, err = os.ReadFile(config.TokenFile)
		if err != nil {
			return nil, err
		}
	}
	if len(config.TokenPrivateKeyFile) > 0 {
		tokenPrivateKey, err = os.ReadFile(config.TokenPrivateKeyFile)
		if err != nil {
			return nil, err
		}
	}
	if len(token) > 0 && len(tokenPrivateKey) == 0 {
		return nil, errors.New("token private key file is required")
	}
	// conStr, err := newConnectionStringFromUrl(databaseUrl)
	temp := new(configurations.ConnectionConfig)
	*temp = *config
	return &Connection{
		State:           Closed,
		connOption:      temp,
		cStrConv:        converters.NewStringConverter(config.CharsetID),
		autoCommit:      true,
		oracleTypeCoder: nil,
		cusTyp:          map[string]types.Object{},
		maxLen: struct {
			varchar   int64
			nvarchar  int64
			raw       int64
			number    int64
			date      int64
			timestamp int64
		}{varchar: 0x7FFF, nvarchar: 0x7FFF, raw: 0x7FFF, number: 0x16, date: 0xB, timestamp: 0xB},
		token:           token,
		tokenPrivateKey: tokenPrivateKey,
	}, nil
}

func (conn *Connection) freeTemporaryLobs() error {
	if len(conn.temporaryLocs) == 0 {
		return nil
	}
	conn.tracer.Printf("Free %d Temporary Lobs", len(conn.temporaryLocs))
	session := conn.session
	freeTemp := func(locators []types.Locator) {
		totalLen := 0
		for _, locator := range locators {
			totalLen += len(locator)
		}
		session.PutTTCFunc(0x11, 0x60)
		session.PutBytes(1)
		session.PutUint(totalLen, 4, true, true)
		session.PutBytes(0, 0, 0, 0, 0, 0, 0)
		session.PutUint(0x80111, 4, true, true)
		session.PutBytes(0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
		for _, locator := range locators {
			session.PutBytes(locator...)
		}
	}
	start := 0
	end := 0
	session.ResetBuffer()
	for start < len(conn.temporaryLocs) {
		end = start + 25000
		if end > len(conn.temporaryLocs) {
			end = len(conn.temporaryLocs)
		}
		freeTemp(conn.temporaryLocs[start:end])
		start += end
	}
	session.PutTTCFunc(0x3, 0x93)
	err := session.Write()
	if err != nil {
		return err
	}
	err = conn.read()
	if err == nil {
		conn.temporaryLocs = nil
	}
	return err
}

// Close the connection by disconnect network session
func (conn *Connection) Close() (err error) {
	err = conn.freeTemporaryLobs()
	if err != nil {
		conn.tracer.Printf("Error free temporary lobs: %v", err)
	}
	tracer := conn.tracer
	tracer.Print("Close")
	// var err error = nil
	if conn.session != nil {
		if conn.inTransaction && !conn.rollbackOnClose() {
			// Oracle commits the open transaction of a session that logs off and rolls back the transaction of a
			// session whose connection ends without a logoff, so a transaction not rolled back here is left to the
			// server by closing the connection without a logoff.
			tracer.Print("Close without logoff: the open transaction was not rolled back")
		} else {
			err = conn.Logoff()
			if err != nil {
				tracer.Print("Logoff with error: ", err)
			}
		}
		conn.session.Disconnect()
		conn.session = nil
	}
	conn.State = Closed
	conn.tracer.Print("Connection Closed")
	_ = conn.tracer.Close()
	return
}

func (conn *Connection) isFastLoginEnabled() bool {
	return conn.session.Context.FastAuthEnabled && conn.connOption.FastLogin
}

// doAuth a login step that occur during open connection
func (conn *Connection) doAuth() error {
	tracer := conn.tracer
	tracer.Print("doAuth")
	authObject := &AuthObject{
		conn:       conn,
		tcpNego:    conn.tcpNego,
		usePadding: false,
	}
	if !conn.isFastLoginEnabled() {
		conn.session.ResetBuffer()
	}
	if len(conn.connOption.UserID) > 0 && len(conn.connOption.Password) > 0 {
		conn.session.PutTTCFunc(0x3, 0x76)
		conn.session.PutBytes(1)
		conn.session.PutUint(len(conn.connOption.UserID), 4, true, true)
		conn.LogonMode = conn.LogonMode | NoNewPass
		conn.session.PutUint(int(conn.LogonMode), 4, true, true)
		conn.session.PutBytes(1, 1, 5, 1, 1)
		if len(conn.connOption.UserID) > 0 {
			conn.session.PutString(conn.connOption.UserID)
		}
		conn.session.PutKeyValString("AUTH_TERMINAL", conn.connOption.ClientInfo.HostName, 0)
		conn.session.PutKeyValString("AUTH_PROGRAM_NM", conn.connOption.ClientInfo.ProgramName, 0)
		conn.session.PutKeyValString("AUTH_MACHINE", conn.connOption.ClientInfo.HostName, 0)
		conn.session.PutKeyValString("AUTH_PID", fmt.Sprintf("%d", conn.connOption.ClientInfo.PID), 0)
		conn.session.PutKeyValString("AUTH_SID", conn.connOption.ClientInfo.OSUserName, 0)
		err := conn.session.Write()
		if err != nil {
			return err
		}

		if conn.isFastLoginEnabled() {
			if conn.connectionCookie == nil {
				err = conn.tcpNego.readMessage()
				if err != nil {
					return err
				}
				conn.tcpNego.ServerFlags |= 2
			}
			conn.dataNego = buildTypeNego(conn.tcpNego, conn)
			conn.dbTimeZone, err = conn.dataNego.read()
			if err != nil {
				return err
			}
		}
		err = authObject.read()
		if err != nil {
			return err
		}
		conn.session.ResetBuffer()
	}
	// if proxyAuth ==> mode |= PROXY
	err := authObject.Write()
	if err != nil {
		return err
	}
	if (len(conn.connOption.UserID) == 0 || len(conn.connOption.Password) == 0) && conn.isFastLoginEnabled() {
		if conn.connectionCookie == nil {
			err = conn.tcpNego.readMessage()
			if err != nil {
				return err
			}
			conn.tcpNego.ServerFlags |= 2
		}
		conn.dataNego = buildTypeNego(conn.tcpNego, conn)
		conn.dbTimeZone, err = conn.dataNego.read()
		if err != nil {
			return err
		}
	}
	stop := false
	for !stop {
		msg, err := conn.session.GetByte()
		if err != nil {
			return err
		}
		switch msg {
		case 8:
			dictLen, err := conn.session.GetInt(2, true, true)
			if err != nil {
				return err
			}
			conn.SessionProperties = make(map[string]string, dictLen)
			for x := 0; x < dictLen; x++ {
				key, val, _, err := conn.session.GetKeyVal()
				if err != nil {
					return err
				}
				conn.SessionProperties[string(key)] = string(val)
			}
		default:
			err = conn.ProcessTCCResponse(msg)
			if err != nil {
				return err
			}
			if msg == 4 || msg == 9 {
				stop = true
			}
			// return errors.New(fmt.Sprintf("message code error: received code %d", msg))
		}
	}

	// if verifyResponse == true
	// conn.authObject.VerifyResponse(conn.SessionProperties["AUTH_SVR_RESPONSE"])
	return nil
}

// loadNLSData get nls data for v2
func (conn *Connection) loadNLSData() error {
	_, err := conn.session.GetInt(2, true, true)
	if err != nil {
		return err
	}
	_, err = conn.session.GetByte()
	if err != nil {
		return err
	}
	length, err := conn.session.GetInt(4, true, true)
	if err != nil {
		return err
	}
	_, err = conn.session.GetByte()
	if err != nil {
		return err
	}
	for i := 0; i < length; i++ {
		nlsKey, nlsVal, nlsCode, err := conn.session.GetKeyVal()
		if err != nil {
			return err
		}
		conn.NLSData.SaveNLSValue(string(nlsKey), string(nlsVal), nlsCode)
	}
	_, err = conn.session.GetInt(4, true, true)
	return err
}

func (conn *Connection) getServerNetworkInformation(code uint8) error {
	session := conn.session
	if code == 0 {
		_, err := session.GetByte()
		return err
	}
	switch code - 1 {
	case 1:
		// receive OCOSPID
		length, err := session.GetInt(2, true, true)
		if err != nil {
			return err
		}
		_, err = session.GetByte()
		if err != nil {
			return err
		}
		_, err = session.GetBytes(length)
		if err != nil {
			return err
		}
	case 3:
		// receive OCSESSRET session return values
		_, err := session.GetInt(2, true, true)
		if err != nil {
			return err
		}
		_, err = session.GetByte()
		if err != nil {
			return err
		}
		length, err := session.GetInt(2, true, true)
		if err != nil {
			return err
		}
		// get nls data
		for i := 0; i < length; i++ {
			nlsKey, nlsVal, nlsCode, err := session.GetKeyVal()
			if err != nil {
				return err
			}
			conn.NLSData.SaveNLSValue(string(nlsKey), string(nlsVal), nlsCode)
		}
		flag, err := session.GetInt(4, true, true)
		if err != nil {
			return err
		}
		sessionID, err := session.GetInt(4, true, true)
		if err != nil {
			return err
		}
		serialID, err := session.GetInt(2, true, true)
		if err != nil {
			return err
		}
		if flag&4 == 4 {
			conn.sessionID = sessionID
			conn.serialID = serialID
			// save session id and serial number to connection
		}
	case 4:
		err := conn.loadNLSData()
		if err != nil {
			return err
		}
	case 6:
		length, err := session.GetInt(4, true, true)
		if err != nil {
			return err
		}
		conn.transactionID, err = session.GetClr()
		if len(conn.transactionID) > length {
			conn.transactionID = conn.transactionID[:length]
		}
	case 7:
		_, err := session.GetInt(2, true, true)
		if err != nil {
			return err
		}
		_, err = session.GetByte()
		if err != nil {
			return err
		}
		_, err = session.GetInt(4, true, true)
		if err != nil {
			return err
		}
		_, err = session.GetInt(4, true, true)
		if err != nil {
			return err
		}
		_, err = session.GetByte()
		if err != nil {
			return err
		}
		_, err = session.GetDlc()
		if err != nil {
			return err
		}
	case 8:
		_, err := session.GetInt(2, true, true)
		if err != nil {
			return err
		}
		_, err = session.GetByte()
		if err != nil {
			return err
		}
	}
	return nil
}

// SaveNLSValue a helper function that convert between nls key and code
func (nls *NLSData) SaveNLSValue(key, value string, code int) {
	key = strings.ToUpper(key)
	if len(key) > 0 {
		switch key {
		case "AUTH_NLS_LXCCURRENCY":
			code = 0
		case "AUTH_NLS_LXCISOCURR":
			code = 1
		case "AUTH_NLS_LXCNUMERICS":
			code = 2
		case "AUTH_NLS_LXCDATEFM":
			code = 7
		case "AUTH_NLS_LXCDATELANG":
			code = 8
		case "AUTH_NLS_LXCTERRITORY":
			code = 9
		case "SESSION_NLS_LXCCHARSET":
			code = 10
		case "AUTH_NLS_LXCSORT":
			code = 11
		case "AUTH_NLS_LXCCALENDAR":
			code = 12
		case "AUTH_NLS_LXLAN":
			code = 16
		case "AL8KW_NLSCOMP":
			code = 50
		case "AUTH_NLS_LXCUNIONCUR":
			code = 52
		case "AUTH_NLS_LXCTIMEFM":
			code = 57
		case "AUTH_NLS_LXCSTMPFM":
			code = 58
		case "AUTH_NLS_LXCTTZNFM":
			code = 59
		case "AUTH_NLS_LXCSTZNFM":
			code = 60
		case "SESSION_NLS_LXCNLSLENSEM":
			code = 61
		case "SESSION_NLS_LXCNCHAREXCP":
			code = 62
		case "SESSION_NLS_LXCNCHARIMP":
			code = 63
		}
	}
	switch code {
	case 0:
		nls.Currency = value
	case 1:
		nls.IsoCurrency = value
	case 2:
		nls.NumericChars = value
	case 7:
		nls.DateFormat = value
	case 8:
		nls.DateLang = value
	case 9:
		nls.Territory = value
	case 10:
		nls.Charset = value
	case 11:
		nls.Sort = value
	case 12:
		nls.Calender = value
	case 16:
		nls.Language = value
	case 50:
		nls.Comp = value
	case 52:
		nls.UnionCurrency = value
	case 57:
		nls.TimeFormat = value
	case 58:
		nls.Timestamp = value
	case 59:
		nls.TTimezoneFormat = value
	case 60:
		nls.NTimezoneFormat = value
	case 61:
		nls.LengthSemantics = value
	case 62:
		nls.NCharConvExcep = value
	case 63:
		nls.NCharConvImp = value
	}
}

func (conn *Connection) Exec(text string, args ...driver.Value) (driver.Result, error) {
	stmt := NewStmt(text, conn)
	defer func() {
		_ = stmt.Close()
	}()
	return stmt.Exec(args)
}

func SetNTSAuth(newNTSManager advanced_nego.NTSAuthInterface) {
	advanced_nego.NTSAuth = newNTSManager
}

var insertQueryBracketsRegexp = lazy_init.NewLazyInit(func() (interface{}, error) {
	return regexp.Compile(`\((.*?)\)`)
})

// BulkInsert mass insert column values into a table
// all columns should pass as an array of values
//func (conn *Connection) BulkInsert(sqlText string, rowNum int, columns ...[]driver.Value) (driver.Result, error) {
//	stmt := NewStmt(sqlText, conn)
//	stmt.autoClose = true
//	input := make([]driver.Value, 100)
//	for x := 0; x < rowNum; x++ {
//		input[x] = NewBatch(columns[x])
//	}
//	result, err := stmt.Exec(input)
//	if err != nil {
//		_ = stmt.Close()
//		return nil, err
//	}
//	err = stmt.Close()
//	return result, err
//	//if conn.State != Opened {
//	//	return nil, &network.OracleError{ErrCode: 6413, ErrMsg: "ORA-06413: Connection not open"}
//	//}
//	//if rowNum == 0 {
//	//	return nil, nil
//	//}
//	//stmt := NewStmt(sqlText, conn)
//	//stmt.arrayBindCount = rowNum
//	//defer func() {
//	//	_ = stmt.Close()
//	//}()
//	//tracer := conn.tracer
//	//tracer.Printf("BulkInsert:\n%s", stmt.text)
//	//tracer.Printf("Row Num: %d", rowNum)
//	//tracer.Printf("Column Num: %d", len(columns))
//	//for idx, col := range columns {
//	//	if len(col) < rowNum {
//	//		return nil, fmt.Errorf("size of column no. %d is less than rowNum", idx)
//	//	}
//	//
//	//	par, err := stmt.NewParam("", col[0], 0, Input)
//	//	if err != nil {
//	//		return nil, err
//	//	}
//	//
//	//	maxLen := par.MaxLen
//	//	maxCharLen := par.MaxCharLen
//	//	dataType := par.DataType
//	//
//	//	for index, val := range col {
//	//		if index == 0 {
//	//			continue
//	//		}
//	//		par.Value = val
//	//		err = par.encodeValue(0, conn)
//	//		if err != nil {
//	//			return nil, err
//	//		}
//	//
//	//		if maxLen < par.MaxLen {
//	//			maxLen = par.MaxLen
//	//		}
//	//
//	//		if maxCharLen < par.MaxCharLen {
//	//			maxCharLen = par.MaxCharLen
//	//		}
//	//
//	//		if par.DataType != dataType && par.DataType != NCHAR {
//	//			dataType = par.DataType
//	//		}
//	//	}
//	//	par.Value = col[0]
//	//	_ = par.encodeValue(0, conn)
//	//	par.MaxLen = maxLen
//	//	par.MaxCharLen = maxCharLen
//	//	par.DataType = dataType
//	//	stmt.Pars = append(stmt.Pars, *par)
//	//}
//	//session := conn.session
//	//session.ResetBuffer()
//	//err := stmt.basicWrite(stmt.getExeOption(), stmt.parse, stmt.define)
//	//for x := 0; x < rowNum; x++ {
//	//	for idx, col := range columns {
//	//		stmt.Pars[idx].Value = col[x]
//	//		err = stmt.Pars[idx].encodeValue(0, conn)
//	//		if err != nil {
//	//			return nil, err
//	//		}
//	//	}
//	//	err = stmt.writePars()
//	//	if err != nil {
//	//		return nil, err
//	//	}
//	//}
//	//err = session.Write()
//	//if err != nil {
//	//	return nil, err
//	//}
//	//dataSet := new(DataSet)
//	//err = stmt.read(dataSet)
//	//if err != nil {
//	//	return nil, err
//	//}
//	//result := new(QueryResult)
//	//if session.Summary != nil {
//	//	result.rowsAffected = int64(session.Summary.CurRowNumber)
//	//}
//	//return result, nil
//}

func (conn *Connection) CheckNamedValue(nv *driver.NamedValue) error {
	if _, ok := nv.Value.(driver.Valuer); ok {
		return driver.ErrSkip
	}

	return nil
}

func (conn *Connection) QueryRowContext(ctx context.Context, query string, args []driver.NamedValue) *DataSet {
	stmt := NewStmt(query, conn)
	stmt.autoClose = true
	rows, err := stmt.QueryContext(ctx, args)
	if err != nil {
		dataSet := &DataSet{}
		dataSet.currentResultSet().lastErr = err
		return dataSet
	}
	dataSet, ok := rows.(*DataSet)
	if !ok {
		dataSet.currentResultSet().lastErr = fmt.Errorf("expected DataSet, got %T", rows)
		return dataSet
	}
	dataSet.Next_()
	return dataSet
}

func WrapRefCursor(ctx context.Context, q Querier, cursor *RefCursor) (*sql.Rows, error) {
	rows, err := cursor.Query()
	if err != nil {
		return nil, err
	}
	return q.QueryContext(ctx, wrapResultset, rows)
}

func (conn *Connection) encodeData(data interface{}) ([]byte, error) {
	par := ParameterInfo{}
	par.Value = data
	err := par.encodeValue(0, conn)
	return par.BValue, err
}

func (conn *Connection) decodeData(data []byte, messageType aq.MessageType, udtName string) (interface{}, error) {
	par := ParameterInfo{
		BasicParameter: parameter_coder.BasicParameter{
			BValue: data,
		},
	}
	var err error
	switch messageType {
	case aq.JSON:
		return nil, errors.New("unsupported")
		//return NewJsonBytes(data)
	case aq.UDT:
		//par.DataType = types.XMLType
		//for name, cust := range conn.cusTyp {
		//	if name == strings.ToUpper(udtName) {
		//		par.cusType = new(Object)
		//		*par.cusType = cust
		//		par.ToID = cust.toid
		//	}
		//}
		//err := decodeObject(conn, &par, nil)
		//if err != nil {
		//	return nil, err
		//}
		//output := reflect.New(par.cusType.typ)
		//err = setFieldValue(output, par.cusType, par.oPrimValue)
		//return output.Interface(), err
	default:
		return nil, errors.New("unsupported message type")
	}
	//err := par.decodeParameterValue(conn, nil)
	return par.Value, err
}
func (conn *Connection) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if query == createLob {
		if len(args) != 1 {
			return nil, fmt.Errorf("CreateLob: expected 1 arguments, got %d", len(args))
		}
		if temp, ok := args[0].Value.(*types.LobStreamer); ok {
			*temp = &LobStream{
				conn: conn,
			}
		} else {
			return nil, fmt.Errorf("CreateLob: unsupported data type %T", args[0].Value)
		}
		//switch data :=  {
		//case string:
		//case []byte:
		//	lobStream := &LobStream{conn: conn}
		//	locator, err := lobStream.CreateTemporaryLocator(0, 0)
		//	if err != nil {
		//		return nil, err
		//	}
		//	err = lobStream.Write(ctx, data)
		//	if err != nil {
		//		return nil, err
		//	}
		//	if temp, ok := args[2].Value.(*[]byte); ok {
		//		*temp = locator
		//	} else {
		//		return nil, fmt.Errorf("CreateLob: for args[2] expected &[]byte, got %T", args[2].Value)
		//	}
		//default:
		//	return nil, fmt.Errorf("CreateLob: unsupported data type %T", args[0].Value)
		//}
		return nil, nil
	}
	if query == connRef {
		if len(args) != 1 {
			return nil, fmt.Errorf("GetConnectionRef: expected 1 arguments, got %d", len(args))
		}
		tempVal := reflect.ValueOf(args[0].Value)
		tempVal.Elem().Set(reflect.ValueOf(conn))
		//args[0].Value = conn
		return nil, nil
	}
	stmt := NewStmt(query, conn)
	stmt.autoClose = true
	result, err := stmt.ExecContext(ctx, args)
	if err != nil {
		_ = stmt.Close()
		return nil, err
	}
	err = stmt.Close()
	return result, err
}

func (conn *Connection) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if query == wrapResultset {
		if len(args) != 1 {
			return nil, errors.New("wrapResultset requires exactly 1 driver.Rows argument")
		}
		rows, ok := args[0].Value.(driver.Rows)
		if !ok {
			return nil, errors.New("wrapResultset argument must be a non-nil driver.Rows")
		}
		switch rv := reflect.ValueOf(rows); rv.Kind() {
		case reflect.Ptr, reflect.Interface, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func:
			if rv.IsNil() {
				return nil, errors.New("wrapResultset argument must be a non-nil driver.Rows")
			}
		}
		return rows, nil
	}
	stmt := NewStmt(query, conn)
	stmt.autoClose = true
	rows, err := stmt.QueryContext(ctx, args)
	if err != nil {
		_ = stmt.Close()
	}
	return rows, err
}

func (conn *Connection) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	//if conn.State != Opened {
	//	return nil, driver.ErrBadConn
	//}
	if conn.State != Opened || !conn.session.Connected {
		if !conn.session.Connected {
			t := time.Now().Local()
			err := conn.OpenWithContext(ctx)
			if err != nil {
				fmt.Printf("[%s][oracle] bad connection, reconnect error [ela: %v][err: %v]\n", time.Now().Format("2006-01-02 15:04:05.000"), time.Since(t), err)
			} else {
				fmt.Printf("[%s][oracle] bad connection, reconnect successful [ela: %v]\n", time.Now().Format("2006-01-02 15:04:05.000"), time.Since(t))
			}
		}
		return nil, driver.ErrBadConn
	}
	conn.tracer.Print("Prepare With Context\n", query)
	done := conn.session.StartContext(ctx)
	defer conn.session.EndContext(done)
	return NewStmt(query, conn), nil
}

func (conn *Connection) ProcessTCCResponse(msgCode uint8) error {
	session := conn.session
	tracer := conn.tracer
	var err error
	switch msgCode {
	case 4:
		// if conn.session.IsBreak() {
		//	if conn.session.RestoreIndex() {
		//		_, _ = conn.session.GetByte()
		//	}
		//	conn.session.ResetBreak()
		// }
		conn.session.Summary, err = network.NewSummary(session)
		if err != nil {
			return err
		}
		tracer.Printf("Summary: RetCode:%d, Error Message:%q", session.Summary.RetCode, string(session.Summary.ErrorMessage))
		if conn.session.HasError() {
			return conn.session.GetError()
		}
	case 8:
		size, err := session.GetInt(2, true, true)
		if err != nil {
			return err
		}
		for x := 0; x < size; x++ {
			_, err = session.GetInt(4, true, true)
			if err != nil {
				return err
			}
		}
		// for x := 0; x < 2; x++ {
		//	_, err = session.GetInt(4, true, true)
		//	if err != nil {
		//		return err
		//	}
		// }
		// for x := 2; x < size; x++ {
		//	_, err = session.GetInt(4, true, true)
		//	if err != nil {
		//		return err
		//	}
		// }
		_, err = session.GetInt(2, true, true)
		if err != nil {
			return err
		}
		size, err = session.GetInt(2, true, true)
		for x := 0; x < size; x++ {
			_, val, num, err := session.GetKeyVal()
			if err != nil {
				return err
			}
			// fmt.Println(key, val, num)
			if num == 163 {
				session.TimeZone = val
				// fmt.Println("session time zone", session.TimeZone)
			}
		}
		if session.TTCVersion >= 4 {
			// get queryID
			size, err = session.GetInt(4, true, true)
			if err != nil {
				return err
			}
			if size > 0 {
				bty, err := session.GetBytes(size)
				if err != nil {
					return err
				}
				if len(bty) >= 8 {
					queryID := binary.LittleEndian.Uint64(bty[size-8:])
					_, _ = os.Stderr.WriteString(fmt.Sprintln("query ID: ", queryID))
				}
			}
		}
		if session.TTCVersion >= 7 {
			length, err := session.GetInt(4, true, true)
			if err != nil {
				return err
			}
			for i := 0; i < length; i++ {
				_, err = session.GetInt(8, true, true)
				if err != nil {
					return err
				}
			}
		}
	case 9:
		if session.HasEOSCapability {
			temp, err := session.GetInt(4, true, true)
			if err != nil {
				return err
			}
			if session.Summary != nil {
				session.Summary.EndOfCallStatus = temp
			}
		}
		if session.HasFSAPCapability {
			if session.Summary == nil {
				session.Summary = new(network.SummaryObject)
			}
			session.Summary.EndToEndECIDSequence, err = session.GetInt(2, true, true)
			if err != nil {
				return err
			}
		}
	case 15:
		warning, err := network.NewWarningObject(session)
		if err != nil {
			return err
		}
		if warning != nil {
			_, _ = os.Stderr.WriteString(fmt.Sprintln(warning))
		}
	case 23:
		opCode, err := session.GetByte()
		if err != nil {
			return err
		}
		err = conn.getServerNetworkInformation(opCode)
		if err != nil {
			return err
		}
	case 28:
		tracer.Print("Fast Negotiation REJECTED by Server")
		err = conn.protocolNegotiation()
		if err != nil {
			return err
		}
		err = conn.dataTypeNegotiation()
		if err != nil {
			return err
		}
	default:
		return errors.New(fmt.Sprintf("TTC error: received code %d during response reading", msgCode))
	}
	return nil
	// cancel loop if = 4 or 9
}

func (conn *Connection) setBad() {
	conn.bad = true
}

// endTransaction commits (0xE) or rolls back (0xF) the transaction open on the connection. When the call fails,
// the transaction's state on the server is unknown: the connection is marked bad, so database/sql does not reuse
// it and Close does not log off with the transaction open.
func (conn *Connection) endTransaction(operationID uint8) error {
	conn.autoCommit = true
	conn.session.ResetBuffer()
	err := (&simpleObject{connection: conn, operationID: operationID}).exec()
	if err != nil {
		conn.setBad()
		return err
	}
	conn.inTransaction = false
	return nil
}

// rollbackOnClose rolls back the transaction open on a connection being closed and reports whether it did. A
// connection marked bad is not used: a reply read for the rollback could belong to an earlier call.
func (conn *Connection) rollbackOnClose() bool {
	if conn.bad || conn.State != Opened {
		return false
	}
	if err := conn.endTransaction(0xF); err != nil {
		conn.tracer.Print("Rollback on close with error: ", err)
		return false
	}
	return true
}

// ResetSession decides responsible for resetting a connection. Part of a keepConnOnRollback condition to decide if to keep a transaction after rollback.
func (conn *Connection) ResetSession(_ context.Context) error {
	if conn.bad {
		return driver.ErrBadConn
	}
	return nil
}

// IsValid validates if a connection has to be discarded. Part of a keepConnOnRollback condition to decide if to keep a transaction after rollback.
func (conn *Connection) IsValid() bool {
	// Connection is valid if it's not marked as bad and is in opened state
	return !conn.bad && conn.State == Opened
}

func (conn *Connection) dataTypeNegotiation() error {
	tracer := conn.tracer
	var err error
	tracer.Print("Data Type Negotiation")
	conn.dataNego = buildTypeNego(conn.tcpNego, conn)
	err = conn.dataNego.write()
	if err != nil {
		return err
	}
	conn.dbTimeZone, err = conn.dataNego.read()
	return err
}

func (conn *Connection) protocolNegotiation() error {
	tracer := conn.tracer
	var err error
	tracer.Print("TCP Negotiation")
	conn.tcpNego = &TCPNego{conn: conn}
	err = conn.tcpNego.write()
	if err != nil {
		return err
	}
	err = conn.tcpNego.readMessage()
	if err != nil {
		return err
	}
	tracer.Print("Server Charset: ", conn.tcpNego.ServerCharset)
	tracer.Print("Server National Charset: ", conn.tcpNego.ServerNCharset)
	conn.tcpNego.ServerFlags |= 2
	return nil
}

func (conn *Connection) appendTemporaryLoc(loc types.Locator) {
	for _, locator := range conn.temporaryLocs {
		if bytes.Equal(loc, locator) {
			return
		}
	}
	conn.temporaryLocs = append(conn.temporaryLocs, loc)
}

func (conn *Connection) GetSession() network.SessionReadWriter {
	return conn.session
}

func (conn *Connection) NewLobStreamer() types.LobStreamer {
	return &LobStream{conn: conn}
}

func (conn *Connection) GetParameterCoder(input interface{}) (parameter_coder.OracleParameterCoder, error) {
	switch input := input.(type) {
	case reflect.Type:
		if coder, ok := conn.goTypeCoder[input]; ok {
			return coder.Copy(), nil
		}

		return nil, fmt.Errorf("no parameter coder registered for go type %s", input.String())
	case string:
		if coder, ok := conn.nameTypeCoder[strings.ToUpper(input)]; ok {
			return coder.Copy(), nil
		}
		return nil, fmt.Errorf("no parameter coder registered for name %s", input)
	case int, int16, int32, int64:
		index := reflect.ValueOf(input).Int()
		if coder, ok := conn.oracleTypeCoder[uint16(index)]; ok {
			return coder.Copy(), nil
		}

		return nil, fmt.Errorf("no parameter coder registered for oracle type %d", index)
	case uint, uint16, uint32, uint64:
		index := reflect.ValueOf(input).Uint()
		if coder, ok := conn.oracleTypeCoder[uint16(index)]; ok {
			return coder.Copy(), nil
		}

		return nil, fmt.Errorf("no parameter coder registered for oracle type %d", index)
	default:
		return nil, fmt.Errorf("accepted values for GetParameterCoder: reflec.Type, int/uint or string")
	}
}

func (conn *Connection) SendTimeAsUTC() bool {
	return conn.dataNego.serverTZVersion > 0 && conn.dataNego.clientTZVersion == conn.dataNego.serverTZVersion
	//return !(conn.dataNego.serverTZVersion > 0 && conn.dataNego.clientTZVersion != conn.dataNego.serverTZVersion)
}

func (conn *Connection) GetDBTimeZone() *time.Location {
	return conn.dbTimeZone
}

func (conn *Connection) GetDBServerTimeZone() *time.Location {
	return conn.dbServerTimeZone
}

func (conn *Connection) TTCVersion() uint8 {
	return conn.session.TTCVersion
}
