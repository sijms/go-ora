package go_ora

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
)

// bfileName reads a name of a BFILE locator at index: a 2-byte length, then its bytes.
// It returns the name and the index after it; ok is false when the name would end past
// the locator, whose lengths come from the server.
func bfileName(locator []byte, index int) (name []byte, next int, ok bool) {
	if index+2 > len(locator) {
		return nil, index, false
	}
	length := int(binary.BigEndian.Uint16(locator[index : index+2]))
	index += 2
	if index+length > len(locator) {
		return nil, index, false
	}
	return locator[index : index+length], index + length, true
}

type BFile struct {
	dirName  string
	fileName string
	Valid    bool
	isOpened bool
	lob      Lob
}

func CreateNullBFile() *BFile {
	return &BFile{Valid: false}
}

func CreateBFile(db *sql.DB, dirName, fileName string) (*BFile, error) {
	output := &BFile{fileName: fileName, dirName: dirName, Valid: true}
	_, err := db.Exec("SELECT :1 FROM DUAL", output)
	if err != nil {
		return nil, err
	}
	return output, nil
}

func CreateBFile2(connection *Connection, dirName, fileName string) (*BFile, error) {
	output := &BFile{fileName: fileName, dirName: dirName, Valid: true}
	err := output.init(connection)
	return output, err
}

func (file *BFile) init(conn *Connection) error {
	if file.Valid {
		dirName := conn.sStrConv.Encode(file.dirName)
		fileName := conn.sStrConv.Encode(file.fileName)
		totalLen := 16 + len(dirName) + len(fileName) + 4
		locatorBuffer := new(bytes.Buffer)
		err := binary.Write(locatorBuffer, binary.BigEndian, uint16(totalLen-2))
		if err != nil {
			return err
		}
		locatorBuffer.Write([]byte{0, 1, 8, 8, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0})
		err = binary.Write(locatorBuffer, binary.BigEndian, uint16(len(dirName)))
		if err != nil {
			return err
		}
		if len(dirName) > 0 {
			locatorBuffer.Write(dirName)
		}
		err = binary.Write(locatorBuffer, binary.BigEndian, uint16(len(fileName)))
		if err != nil {
			return err
		}
		if len(fileName) > 0 {
			locatorBuffer.Write(fileName)
		}
		file.lob.connection = conn
		file.lob.sourceLocator = locatorBuffer.Bytes()
		file.lob.sourceLen = locatorBuffer.Len()
	}
	return nil
}

func (file *BFile) GetDirName() string {
	return file.dirName
}

func (file *BFile) GetFileName() string {
	return file.fileName
}

func (file *BFile) IsOpen() bool {
	return file.isOpened
}

func (file *BFile) isInit() bool {
	return len(file.lob.sourceLocator) > 0
}

func (file *BFile) Open() error {
	if file.isOpened {
		return nil
	}
	if !file.isInit() {
		return errors.New("BFile is not initialized")
	}
	tracer := file.lob.connection.tracer
	tracer.Print("Open BFile: ")
	err := file.lob.open(0xB, 0x100)
	if err != nil {
		return err
	}
	file.isOpened = true
	return nil
}

func (file *BFile) OpenContext(ctx context.Context) error {
	if file.isOpened {
		return nil
	}
	if !file.isInit() {
		return errors.New("BFile is not initialized")
	}
	if file.lob.connection.State != Opened {
		file.lob.connection.setBad()
		return driver.ErrBadConn
	}
	tracer := file.lob.connection.tracer
	tracer.Print("Open BFile with Context: ")
	session := file.lob.connection.session
	done := session.StartContext(ctx)
	defer session.EndContext(done)
	err := file.lob.open(0xB, 0x100)
	if err != nil {
		return err
	}
	file.isOpened = true
	return nil
}
func (file *BFile) Close() error {
	if !file.isOpened {
		return nil
	}
	if !file.isInit() {
		return errors.New("BFile is not initialized")
	}
	err := file.lob.close(0x200)
	if err != nil {
		return err
	}
	file.isOpened = false
	return nil
}

func (file *BFile) Exists() (bool, error) {
	if !file.isOpened {
		return false, errors.New("invalid operation on closed object")
	}
	if !file.isInit() {
		return false, errors.New("BFile is not initialized")
	}
	file.lob.initialize()
	file.lob.bNullO2U = true
	session := file.lob.connection.session
	session.ResetBuffer()
	file.lob.writeOp(0x800)
	err := session.Write()
	if err != nil {
		return false, err
	}
	err = file.lob.read()
	if err != nil {
		return false, err
	}
	return file.lob.isNull, nil
}

func (file *BFile) GetLength() (int64, error) {
	if !file.isOpened {
		return 0, errors.New("invalid operation on closed object")
	}
	return file.lob.getSize()
}

func (file *BFile) Read() ([]byte, error) {
	return file.ReadContext(context.Background())
}
func (file *BFile) ReadContext(ctx context.Context) ([]byte, error) {
	return file.lob.getDataWithOffsetSize(ctx, 0, 0)
}
func (file *BFile) ReadFromPos(pos int64) ([]byte, error) {
	return file.ReadFromPosContext(context.Background(), pos)
}
func (file *BFile) ReadFromPosContext(ctx context.Context, pos int64) ([]byte, error) {
	return file.lob.getDataWithOffsetSize(ctx, pos, 0)
}
func (file *BFile) ReadBytesFromPos(pos, count int64) ([]byte, error) {
	return file.ReadBytesFromPosContext(context.Background(), pos, count)
}
func (file *BFile) ReadBytesFromPosContext(ctx context.Context, pos, count int64) ([]byte, error) {
	return file.lob.getDataWithOffsetSize(ctx, pos, count)
}

// ReadBytesFromPosIntoContext reads what ReadBytesFromPosContext reads, and appends it to dst, returning the extended
// slice. ReadBytesFromPosContext returns a slice of the file's own buffer, which the next read reuses, so callers copy
// it. Reading into a buffer the caller keeps, such as dst[:0], skips that copy and the file's buffer.
func (file *BFile) ReadBytesFromPosIntoContext(ctx context.Context, pos, count int64, dst []byte) ([]byte, error) {
	return file.lob.appendDataWithOffsetSize(ctx, pos, count, dst)
}

func (file *BFile) Scan(value interface{}) error {
	if value == nil {
		file.Valid = false
		file.fileName = ""
		file.dirName = ""
		file.lob.sourceLocator = nil
		file.lob.sourceLen = 0
		return nil
	}
	switch temp := value.(type) {
	case *BFile:
		file = temp
	case BFile:
		*file = temp
	default:
		return errors.New("BFILE column type require BFile value")
	}
	return nil
}

func (file BFile) SetDataType(_ *Connection, par *ParameterInfo) error {
	par.DataType = OCIFileLocator
	return nil
}
