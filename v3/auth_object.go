package go_ora

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/des"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/sijms/go-ora/v3/configurations"
	"github.com/sijms/go-ora/v3/network"
	"github.com/sijms/go-ora/v3/network/security"
)

// E infront of the variable means encrypted
type AuthObject struct {
	EServerSessKey   string
	EClientSessKey   string
	EPassword        string
	ESpeedyKey       string
	ServerSessKey    []byte
	ClientSessKey    []byte
	KeyHash          []byte
	Salt             string
	pbkdf2ChkSalt    string
	pbkdf2VgenCount  int
	pbkdf2SderCount  int
	globalUniqueDBID string
	usePadding       bool
	//customHash       bool
	VerifierType int
	tcpNego      *TCPNego
	conn         *Connection
}

const (
	minPBKDF2VgenCount = 4096
	minPBKDF2SderCount = 3
	maxPBKDF2Count     = 1000000
)

func hasServerCompileTimeCap(tcpNego *TCPNego, idx int, bit byte) bool {
	return tcpNego != nil && len(tcpNego.ServerCompileTimeCaps) > idx && tcpNego.ServerCompileTimeCaps[idx]&bit != 0
}

func validateAllowedLogonVersion(allowedVersion string, verifierType int, tcpNego *TCPNego) error {
	if allowedVersion != "" {
		normalized, err := configurations.NormalizeAllowedLogonVersion(allowedVersion)
		if err != nil {
			return network.NewOracleError(28040)
		}
		allowedVersion = normalized
	}
	has12cCap := hasServerCompileTimeCap(tcpNego, 4, 32)
	switch allowedVersion {
	case "", "8", "9", "10":
		if verifierType == 18453 && !has12cCap {
			return network.NewOracleError(28041)
		}
		return nil
	case "11":
		if verifierType == 6949 || (verifierType == 18453 && has12cCap) {
			return nil
		}
		return network.NewOracleError(28040)
	case "12":
		if (verifierType == 6949 && hasServerCompileTimeCap(tcpNego, 4, 2)) || (verifierType == 18453 && has12cCap) {
			return nil
		}
		return network.NewOracleError(28040)
	case "12a":
		if verifierType == 18453 && has12cCap {
			return nil
		}
		return network.NewOracleError(28040)
	default:
		return network.NewOracleError(28040)
	}
}

// create authentication object through reading data from network
//func newAuthObject(conn *Connection) (*AuthObject, error) {
//	session := conn.session
//	ret := new(AuthObject)
//	ret.conn = conn
//	ret.tcpNego = conn.tcpNego
//	ret.usePadding = false
//	//ret.customHash = ret.tcpNego.ServerCompileTimeCaps[4]&32 != 0
//
//}

func (obj *AuthObject) read() error {
	loop := true
	session := obj.conn.session
	for loop {
		messageCode, err := session.GetByte()
		if err != nil {
			return err
		}
		switch messageCode {
		case 8:
			dictLen, err := session.GetInt(4, true, true)
			if err != nil {
				return err
			}
			for x := 0; x < dictLen; x++ {
				key, val, num, err := session.GetKeyVal()
				if err != nil {
					return err
				}
				if bytes.Equal(key, []byte("AUTH_SESSKEY")) {
					if len(obj.EServerSessKey) == 0 {
						obj.EServerSessKey = string(val)
					}
				} else if bytes.Equal(key, []byte("AUTH_VFR_DATA")) {
					if len(obj.Salt) == 0 {
						obj.Salt = string(val)
						obj.VerifierType = num
					}
				} else if bytes.Equal(key, []byte("AUTH_PBKDF2_CSK_SALT")) {
					if len(obj.pbkdf2ChkSalt) == 0 {
						cskSalt := string(val)
						decoded, err := hex.DecodeString(cskSalt)
						if len(cskSalt) != 32 || err != nil || len(decoded) != 16 {
							return network.NewOracleError(28041)
						}
						obj.pbkdf2ChkSalt = cskSalt
					}
				} else if bytes.Equal(key, []byte("AUTH_PBKDF2_VGEN_COUNT")) {
					if obj.pbkdf2VgenCount == 0 {
						vgenCount, err := strconv.Atoi(string(val))
						if err != nil || vgenCount > maxPBKDF2Count {
							return network.NewOracleError(28041)
						}
						if vgenCount < minPBKDF2VgenCount {
							vgenCount = minPBKDF2VgenCount
						}
						obj.pbkdf2VgenCount = vgenCount
					}
				} else if bytes.Equal(key, []byte("AUTH_PBKDF2_SDER_COUNT")) {
					if obj.pbkdf2SderCount == 0 {
						sderCount, err := strconv.Atoi(string(val))
						if err != nil || sderCount > maxPBKDF2Count {
							return network.NewOracleError(28041)
						}
						if sderCount < minPBKDF2SderCount {
							sderCount = minPBKDF2SderCount
						}
						obj.pbkdf2SderCount = sderCount
					}
				}
			}
		// case 15:
		//	warning, err := network.NewWarningObject(conn.session)
		//	if err != nil {
		//		return nil, err
		//	}
		//	if warning != nil {
		//		fmt.Println(warning)
		//	}
		// case 23:
		//	opCode, err := conn.session.GetByte()
		//	if err != nil {
		//		return nil, err
		//	}
		//	err = conn.getServerNetworkInformation(opCode)
		//	if err != nil {
		//		return nil, err
		//	}
		default:
			err = obj.conn.ProcessTCCResponse(messageCode)
			if err != nil {
				return err
			}
			if messageCode == 4 {
				if session.HasError() {
					return session.GetError()
				}
				loop = false
			}
			// return nil, errors.New(fmt.Sprintf("message code error: received code %d and expected code is 8", messageCode))
		}
	}
	if len(obj.EServerSessKey) != 64 && len(obj.EServerSessKey) != 96 {
		return errors.New("session key should be either 64, 96 bytes long")
	}
	var username, password, allowedLogonVersion string
	if obj.conn != nil && obj.conn.connOption != nil {
		username = obj.conn.connOption.UserID
		password = obj.conn.connOption.Password
		allowedLogonVersion = obj.conn.connOption.AllowedLogonVersion
	}
	if err := validateAllowedLogonVersion(allowedLogonVersion, obj.VerifierType, obj.tcpNego); err != nil {
		return err
	}
	if obj.VerifierType != 2361 && obj.VerifierType != 6949 && obj.VerifierType != 18453 {
		return errors.New("unsupported verifier type")
	}
	if hasServerCompileTimeCap(obj.tcpNego, 4, 32) || obj.VerifierType == 18453 {
		decodedCSKSalt, err := hex.DecodeString(obj.pbkdf2ChkSalt)
		if len(obj.pbkdf2ChkSalt) != 32 || err != nil || len(decodedCSKSalt) != 16 {
			return network.NewOracleError(28041)
		}
		if obj.pbkdf2SderCount == 0 {
			obj.pbkdf2SderCount = minPBKDF2SderCount
		}
	}
	var key []byte
	var speedyKey []byte
	padding := false
	var err error

	if obj.VerifierType == 2361 {
		key, err = getKeyFromUserNameAndPassword(username, password)
		if err != nil {
			return err
		}
	} else if obj.VerifierType == 6949 {
		if !hasServerCompileTimeCap(obj.tcpNego, 4, 2) {
			padding = true
		}
		result, err := hex.DecodeString(obj.Salt)
		if err != nil {
			return err
		}
		result = append([]byte(password), result...)
		hash := sha1.New()
		_, err = hash.Write(result)
		if err != nil {
			return err
		}
		key = hash.Sum(nil)           // 20 byte key
		key = append(key, 0, 0, 0, 0) // 24 byte key
	} else if obj.VerifierType == 18453 {
		if obj.pbkdf2VgenCount == 0 {
			obj.pbkdf2VgenCount = minPBKDF2VgenCount
		}
		salt, err := hex.DecodeString(obj.Salt)
		if err != nil || len(salt) == 0 {
			return network.NewOracleError(28041)
		}
		message := append(salt, []byte("AUTH_PBKDF2_SPEEDY_KEY")...)
		speedyKey = generateSpeedyKey(message, []byte(password), obj.pbkdf2VgenCount)

		buffer := append(speedyKey, salt...)
		hash := sha512.New()
		hash.Write(buffer)
		key = hash.Sum(nil)[:32]
	} else {
		return errors.New("unsupported verifier type")
	}
	// get the server session key
	obj.ServerSessKey, err = decryptSessionKey(padding, key, obj.EServerSessKey)
	if err != nil {
		return err
	}

	// note if serverSessKey length is less than the expected length according to verifier generate random one
	// generate new key for client
	obj.ClientSessKey = make([]byte, len(obj.ServerSessKey))
	for {
		_, err = rand.Read(obj.ClientSessKey)
		if err != nil {
			return err
		}
		if !bytes.Equal(obj.ClientSessKey, obj.ServerSessKey) {
			break
		}
	}

	// encrypt the client key
	obj.EClientSessKey, err = encryptSessionKey(padding, key, obj.ClientSessKey)
	if err != nil {
		return err
	}

	// get the hash key form server and client session key
	obj.conn.newKey, err = obj.generatePasswordEncKey()
	if err != nil {
		return err
	}
	if obj.VerifierType == 18453 {
		padding = false
	} else {
		padding = true
	}
	// encrypt the password
	obj.EPassword, err = encryptPassword([]byte(password), obj.conn.newKey, true)
	if err != nil {
		return err
	}
	if obj.VerifierType == 18453 {
		obj.ESpeedyKey, err = encryptPassword(speedyKey, obj.conn.newKey, padding)
		if err != nil {
			return err
		}
	}
	return nil
}

// write authentication data to network
func (obj *AuthObject) Write() error {
	// conn.connOption, conn.LogonMode,
	session := obj.conn.session
	connOption := obj.conn.connOption
	mode := obj.conn.LogonMode
	keys := make([]string, 0, 20)
	values := make([]string, 0, 20)
	flags := make([]uint8, 0, 20)
	appendKeyVal := func(key, val string, f uint8) {
		keys = append(keys, key)
		values = append(values, val)
		flags = append(flags, f)
	}
	index := 0
	appendKeyVal("AUTH_CLIENT_CAPABILITIES", "1", 0)
	index++
	if len(obj.EClientSessKey) > 0 {
		appendKeyVal("AUTH_SESSKEY", obj.EClientSessKey, 1)
		index++
	}
	if len(obj.EPassword) > 0 {
		appendKeyVal("AUTH_PASSWORD", obj.EPassword, 0)
		index++
	}
	if len(obj.ESpeedyKey) > 0 {
		appendKeyVal("AUTH_PBKDF2_SPEEDY_KEY", obj.ESpeedyKey, 0)
		index++
	}
	appendKeyVal("AUTH_TERMINAL", connOption.ClientInfo.HostName, 0)
	index++
	appendKeyVal("AUTH_PROGRAM_NM", connOption.ClientInfo.ProgramName, 0)
	index++
	appendKeyVal("AUTH_MACHINE", connOption.ClientInfo.HostName, 0)
	index++
	appendKeyVal("AUTH_PID", fmt.Sprintf("%d", connOption.ClientInfo.PID), 0)
	index++
	if len(connOption.ClientInfo.OSUserName) > 0 {
		appendKeyVal("AUTH_SID", connOption.ClientInfo.OSUserName, 0)
		index++
	}
	appendKeyVal("AUTH_CONNECT_STRING", connOption.ConnectionData(), 0)
	index++
	appendKeyVal("SESSION_CLIENT_CHARSET", strconv.Itoa(int(obj.tcpNego.ServerCharset)), 0)
	index++
	appendKeyVal("SESSION_CLIENT_LIB_TYPE", "0", 0)
	index++
	appendKeyVal("SESSION_CLIENT_DRIVER_NAME", connOption.ClientInfo.DriverName, 0)
	index++
	appendKeyVal("SESSION_CLIENT_VERSION", "3.0.0.0", 0)
	index++
	appendKeyVal("SESSION_CLIENT_LOBATTR", "1", 0)
	index++
	_, offset := time.Now().Zone()
	tz := ""
	if offset == 0 {
		tz = "00:00"
	} else {
		hours := int8(offset / 3600)

		minutes := int8((offset / 60) % 60)
		if minutes < 0 {
			minutes = minutes * -1
		}
		tz = fmt.Sprintf("%+03d:%02d", hours, minutes)
	}
	appendKeyVal("AUTH_ENABLED_ROLE_NAMES", "", 1)
	index++
	appendKeyVal("AUTH_ALTER_SESSION",
		fmt.Sprintf("ALTER SESSION SET NLS_LANGUAGE='%s' NLS_TERRITORY='%s'  TIME_ZONE='%s'\x00",
			connOption.Language, connOption.Territory, tz), 1)
	index++
	if len(connOption.ProxyClientName) > 0 {
		appendKeyVal("PROXY_CLIENT_NAME", connOption.ProxyClientName, 0)
		index++
	}
	if len(obj.conn.token) > 0 {
		addr := obj.conn.connOption.GetActiveServer(false)
		if addr != nil {
			serviceName := obj.conn.connOption.ServiceName
			header := generateTokenHeader(addr.Addr, serviceName, addr.Port)
			signature, err := signTokenHeader(header, obj.conn.tokenPrivateKey)
			if err != nil {
				return err
			}
			appendKeyVal("AUTH_TOKEN", string(obj.conn.token), 0)
			index++
			appendKeyVal("AUTH_HEADER", header, 0)
			index++
			appendKeyVal("AUTH_SIGNATURE", signature, 0)
			index++
		}
	}
	//session.ResetBuffer()
	session.PutTTCFunc(0x3, 0x73)
	if len(connOption.UserID) > 0 {
		session.PutBytes(1)
		session.PutInt(len(connOption.UserID), 4, true, true)
	} else {
		session.PutBytes(0, 0)
	}
	// if proxy auth logonMode |= 0x400
	if len(connOption.UserID) > 0 && len(obj.EPassword) > 0 {
		mode |= UserAndPass
	}
	session.PutUint(int(mode|NoNewPass), 4, true, true)
	session.PutBytes(1)
	session.PutUint(index, 4, true, true)
	session.PutBytes(1, 1)
	if len(connOption.UserID) > 0 {
		session.PutString(connOption.UserID)
	}
	for i := 0; i < index; i++ {
		session.PutKeyValString(keys[i], values[i], flags[i])
	}
	if (len(obj.conn.connOption.UserID) == 0 || len(obj.conn.connOption.Password) == 0) && obj.conn.isFastLoginEnabled() {
		return session.WriteRPC(false, true)
	} else {
		return session.Write()
	}

}

func generateSpeedyKey(buffer, key []byte, turns int) []byte {
	mac := hmac.New(sha512.New, key)
	mac.Write(append(buffer, 0, 0, 0, 1))
	firstHash := mac.Sum(nil)
	tempHash := make([]byte, len(firstHash))
	copy(tempHash, firstHash)
	for index1 := 2; index1 <= turns; index1++ {
		// mac = hmac.New(sha512.New, []byte("ter1234"))
		mac.Reset()
		mac.Write(tempHash)
		tempHash = mac.Sum(nil)
		for index2 := 0; index2 < 64; index2++ {
			firstHash[index2] = firstHash[index2] ^ tempHash[index2]
		}
	}
	return firstHash
}

func getKeyFromUserNameAndPassword(username string, password string) ([]byte, error) {
	username = strings.ToUpper(username)
	password = strings.ToUpper(password)
	extendString := func(str string) []byte {
		ret := make([]byte, len(str)*2)
		for index, char := range []byte(str) {
			ret[index*2] = 0
			ret[index*2+1] = char
		}
		return ret
	}
	buffer := append(extendString(username), extendString(password)...)
	if len(buffer)%8 > 0 {
		buffer = append(buffer, make([]byte, 8-len(buffer)%8)...)
	}
	key := []byte{1, 35, 69, 103, 137, 171, 205, 239}

	DesEnc := func(input []byte, key []byte) ([]byte, error) {
		ret := make([]byte, 8)
		enc, err := des.NewCipher(key)
		if err != nil {
			return nil, err
		}
		for x := 0; x < len(input)/8; x++ {
			for y := 0; y < 8; y++ {
				ret[y] = uint8(int(ret[y]) ^ int(input[x*8+y]))
			}
			output := make([]byte, 8)
			enc.Encrypt(output, ret)
			copy(ret, output)
		}
		return ret, nil
	}
	key1, err := DesEnc(buffer, key)
	if err != nil {
		return nil, err
	}
	key2, err := DesEnc(buffer, key1)
	if err != nil {
		return nil, err
	}
	// function OSLogonHelper.Method1_bytearray (DecryptSessionKey)
	return append(key2, make([]byte, 8)...), nil
}

// decrypt session key that come from the server
func decryptSessionKey(padding bool, encKey []byte, sessionKey string) ([]byte, error) {
	result, err := hex.DecodeString(sessionKey)
	if err != nil {
		return nil, err
	}
	blk, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, err
	}
	//if padding {
	//	result = PKCS5Padding(result, blk.BlockSize())
	//}
	enc := cipher.NewCBCDecrypter(blk, make([]byte, 16))
	output := make([]byte, len(result))
	enc.CryptBlocks(output, result)
	cutLen := 0
	if padding {
		num := int(output[len(output)-1])
		if num < enc.BlockSize() {
			apply := true
			for x := len(output) - num; x < len(output); x++ {
				if output[x] != uint8(num) {
					apply = false
					break
				}
			}
			if apply {
				cutLen = int(output[len(output)-1])
			}
		}
	}
	return output[:len(output)-cutLen], nil
}

// encrypt session key that generated from the client
func encryptSessionKey(padding bool, encKey []byte, sessionKey []byte) (string, error) {
	blk, err := aes.NewCipher(encKey)
	if err != nil {
		return "", err
	}
	enc := cipher.NewCBCEncrypter(blk, make([]byte, 16))
	originalLen := len(sessionKey)
	sessionKey = security.PKCS5Padding(sessionKey, blk.BlockSize())
	//if padding {
	//
	//}
	output := make([]byte, len(sessionKey))
	enc.CryptBlocks(output, sessionKey)
	if !padding {
		return fmt.Sprintf("%X", output[:originalLen]), nil
	}
	return fmt.Sprintf("%X", output), nil

	// cryptoServiceProvider.Mode = CipherMode.CBC;
	// cryptoServiceProvider.KeySize = key.Length * 8;
	// cryptoServiceProvider.BlockSize = O5LogonHelper.d;
	// cryptoServiceProvider.Key = key;
	// cryptoServiceProvider.IV = O5LogonHelper.f;
	// numArray = cryptoServiceProvider.CreateEncryptor().TransformFinalBlock(buffer, 0, buffer.Length);
}

// encrypt user password
func encryptPassword(password, key []byte, padding bool) (string, error) {
	buff1 := make([]byte, 0x10)
	_, err := rand.Read(buff1)
	if err != nil {
		return "", nil
	}
	buffer := append(buff1, password...)
	return encryptSessionKey(padding, key, buffer)
}

// generate encryption key for the password this depends on database verifier type
func (obj *AuthObject) generatePasswordEncKey() ([]byte, error) {
	hash := md5.New()
	key1 := obj.ServerSessKey
	key2 := obj.ClientSessKey
	start := 16

	if hasServerCompileTimeCap(obj.tcpNego, 4, 32) {
		var keyBuffer string
		var retKeyLen int
		switch obj.VerifierType {
		case 2361:
			buffer := append(key2[:len(key2)/2], key1[:len(key1)/2]...)
			keyBuffer = fmt.Sprintf("%X", buffer)
			retKeyLen = 16
		case 6949:
			buffer := append(key2[:24], key1[:24]...)
			keyBuffer = fmt.Sprintf("%X", buffer)
			retKeyLen = 24
		case 18453:
			buffer := append(key2, key1...)
			keyBuffer = fmt.Sprintf("%X", buffer)
			retKeyLen = 32
		default:
			return nil, errors.New("unsupported verifier type")
		}
		df2key, err := hex.DecodeString(obj.pbkdf2ChkSalt)
		if err != nil {
			return nil, err
		}
		return generateSpeedyKey(df2key, []byte(keyBuffer), obj.pbkdf2SderCount)[:retKeyLen], nil
	} else {
		switch obj.VerifierType {
		case 2361:
			buffer := make([]byte, 16)
			for x := 0; x < 16; x++ {
				buffer[x] = key1[x+start] ^ key2[x+start]
			}
			_, err := hash.Write(buffer)
			if err != nil {
				return nil, err
			}
			return hash.Sum(nil), nil
		case 6949:
			buffer := make([]byte, 24)
			for x := 0; x < 24; x++ {
				buffer[x] = key1[x+start] ^ key2[x+start]
			}
			_, err := hash.Write(buffer[:16])
			if err != nil {
				return nil, err
			}
			ret := hash.Sum(nil)
			hash.Reset()
			_, err = hash.Write(buffer[16:])
			if err != nil {
				return nil, err
			}
			ret = append(ret, hash.Sum(nil)...)
			return ret[:24], nil
		default:
			return nil, errors.New("unsupported verifier type")
		}
	}
}

//func (obj *AuthObject) VerifyResponse(response string) bool {
//	key, err := decryptSessionKey(true, obj.KeyHash, response)
//	if err != nil {
//		fmt.Println(err)
//		return false
//	}
//	//fmt.Printf("%#v\n", key)
//	return bytes.Compare(key[16:], []byte{83, 69, 82, 86, 69, 82, 95, 84, 79, 95, 67, 76, 73, 69, 78, 84}) == 0
//	//KZSR_SVR_RESPONSE = new byte[16]{ (byte) 83, (byte) 69, (byte) 82, (byte) 86, (byte) 69, (byte) 82, (byte) 95, (byte) 84, (byte) 79,
//	//(byte) 95, (byte) 67, (byte) 76, (byte) 73, (byte) 69, (byte) 78, (byte) 84 };
//
//}

//func (obj *AuthObject) TestResponse(password, pbkdf2ChkSalt string, vGenCount, sDerCount int) error {
//	padding := false
//	obj.pbkdf2ChkSalt = pbkdf2ChkSalt
//	obj.pbkdf2VgenCount = vGenCount
//	obj.pbkdf2SderCount = sDerCount
//	obj.tcpNego = &TCPNego{
//		MessageCode:           0,
//		ProtocolServerVersion: 0,
//		ProtocolServerString:  "",
//		OracleVersion:         0,
//		ServerCharset:         0,
//		ServerFlags:           0,
//		CharsetElem:           0,
//		ServernCharset:        0,
//		ServerCompileTimeCaps: []byte{0, 0, 0, 0, 32},
//		ServerRuntimeCaps:     nil,
//	}
//	salt, err := hex.DecodeString(obj.Salt)
//	if err != nil {
//		return err
//	}
//	message := append(salt, []byte("AUTH_PBKDF2_SPEEDY_KEY")...)
//	speedyKey := generateSpeedyKey(message, []byte(password), obj.pbkdf2VgenCount)
//
//	buffer := append(speedyKey, salt...)
//	hash := sha512.New()
//	hash.Write(buffer)
//	key := hash.Sum(nil)[:32]
//	obj.ServerSessKey, err = decryptSessionKey(padding, key, obj.EServerSessKey)
//	if err != nil {
//		return err
//	}
//	obj.ClientSessKey, err = decryptSessionKey(padding, key, obj.EClientSessKey)
//	if err != nil {
//		return err
//	}
//	newKey, err := obj.generatePasswordEncKey()
//	if err != nil {
//		return err
//	}
//	fmt.Println(decryptSessionKey(padding, newKey, obj.EPassword))
//
//	obj.EPassword, err = encryptPassword([]byte(password), newKey, false)
//	if err != nil {
//		return err
//	}
//	obj.ESpeedyKey, err = encryptPassword(speedyKey, newKey, false)
//	return err
//}
