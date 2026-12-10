// Package fedid 生成与校验服务器间协议使用的联邦标识（见 docs/protocol/v1.md 第 1 节）。
//
// 用户地址为 `<name>@<domain>`，房间与事件 ID 为 `<ulid>@<domain>`，密钥 ID 为 `<domain>#<kid>`。
// 所有标识都不含 `/` 与空白字符，可以直接用作 URL 路径段。
package fedid

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// crockford 是 ULID 使用的 Crockford Base32 字母表（不含 I、L、O、U）。
const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// ulidLen 是 ULID 文本长度：10 位时间戳 + 16 位随机数。
const ulidLen = 26

// ErrInvalid 是所有格式校验失败的根错误，调用方可以用 errors.Is 判断。
var ErrInvalid = errors.New("fedid: invalid identifier")

// NewULID 按 now 的毫秒时间戳与 80 位加密随机数生成一个 ULID。
func NewULID(now time.Time) string {
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], uint64(now.UnixMilli())<<16)
	if _, err := rand.Read(b[6:]); err != nil {
		// crypto/rand 在受支持平台上不会失败；失败意味着系统熵源不可用，继续运行会产生可预测 ID。
		panic(fmt.Sprintf("fedid: crypto/rand failed: %v", err))
	}
	return encodeULID(b)
}

// DeterministicULID 由 seed 派生一个稳定的 ULID，用于需要可重放幂等键的派生事件（如成员快照）。
func DeterministicULID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	var b [16]byte
	copy(b[:], sum[:16])
	return encodeULID(b)
}

func encodeULID(b [16]byte) string {
	// 128 位按 5 位一组编码：首字符只承载最高 3 位，因此恒不超过 '7'，其余 25 个字符各 5 位。
	hi := binary.BigEndian.Uint64(b[:8])
	lo := binary.BigEndian.Uint64(b[8:])
	out := make([]byte, ulidLen)
	for i := ulidLen - 1; i >= 0; i-- {
		out[i] = crockford[lo&0x1f]
		lo = lo>>5 | hi<<59
		hi >>= 5
	}
	return string(out)
}

// NewRoomID 生成由 domain 持有的新房间 ID。
func NewRoomID(domain string, now time.Time) string { return NewULID(now) + "@" + domain }

// NewEventID 生成来源为 domain 的新事件 ID。
func NewEventID(domain string, now time.Time) string { return NewULID(now) + "@" + domain }

// User 拼接用户联邦地址；调用方需保证 name 与 domain 已通过校验。
func User(name, domain string) string { return name + "@" + domain }

// ParseUser 拆分并校验用户联邦地址 `<name>@<domain>`。
func ParseUser(id string) (name, domain string, err error) {
	name, domain, ok := strings.Cut(id, "@")
	if !ok || !ValidName(name) || !ValidDomain(domain) {
		return "", "", fmt.Errorf("%w: user %q", ErrInvalid, id)
	}
	return name, domain, nil
}

// ParseULIDRef 拆分并校验房间或事件 ID `<ulid>@<domain>`。
func ParseULIDRef(id string) (ulid, domain string, err error) {
	ulid, domain, ok := strings.Cut(id, "@")
	if !ok || !ValidULID(ulid) || !ValidDomain(domain) {
		return "", "", fmt.Errorf("%w: id %q", ErrInvalid, id)
	}
	return ulid, domain, nil
}

// Domain 返回任意 `<x>@<domain>` 标识中的域名部分；格式不合法时返回空串。
func Domain(id string) string {
	_, domain, ok := strings.Cut(id, "@")
	if !ok || !ValidDomain(domain) {
		return ""
	}
	return domain
}

// ValidName 判断用户名部分是否满足 `[A-Za-z0-9._-]{1,64}`。
func ValidName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for i := range len(name) {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// ValidKID 判断密钥 ID 是否满足 `[A-Za-z0-9._-]{1,64}`（与用户名字符集相同）。
func ValidKID(kid string) bool { return ValidName(kid) }

// ValidULID 判断 s 是否为 26 位大写 Crockford Base32 ULID，且首字符不超过 '7'。
func ValidULID(s string) bool {
	if len(s) != ulidLen || s[0] > '7' {
		return false
	}
	for i := range len(s) {
		if !strings.ContainsRune(crockford, rune(s[i])) {
			return false
		}
	}
	return true
}

// ValidDomain 判断服务器域名是否为小写 RFC 1123 主机名，可附带用于联调的端口。
func ValidDomain(d string) bool {
	host := d
	if h, p, err := net.SplitHostPort(d); err == nil {
		port, perr := strconv.Atoi(p)
		if perr != nil || port < 1 || port > 65535 {
			return false
		}
		host = h
	}
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

// KeyID 拼接密钥 ID `<domain>#<kid>`。
func KeyID(domain, kid string) string { return domain + "#" + kid }

// ParseKeyID 拆分并校验密钥 ID `<domain>#<kid>`。
func ParseKeyID(keyID string) (domain, kid string, err error) {
	domain, kid, ok := strings.Cut(keyID, "#")
	if !ok || !ValidDomain(domain) || !ValidKID(kid) {
		return "", "", fmt.Errorf("%w: key id %q", ErrInvalid, keyID)
	}
	return domain, kid, nil
}
