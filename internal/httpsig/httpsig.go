// Package httpsig 实现服务器间协议用到的 RFC 9421 HTTP Message Signatures 子集与 RFC 9530 Content-Digest。
//
// 支持的组件：派生组件 @method、@target-uri、@authority、@scheme、@path、@query，以及任意 HTTP 字段（小写名）。
// 不支持组件参数（如 ;sf、;key、;req）；遇到时按格式错误拒绝。签名算法只实现 ed25519。
// 本包只负责签名基构造、序列化与验签，时间窗、nonce、必签组件等策略由调用方执行。
package httpsig

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// 规范定义的请求头名称。
const (
	HeaderSignatureInput = "Signature-Input"
	HeaderSignature      = "Signature"
	HeaderContentDigest  = "Content-Digest"
)

// ErrMalformed 表示签名相关头字段无法按结构化字段语法解析。
var ErrMalformed = errors.New("httpsig: malformed header")

// ErrVerify 表示签名或摘要校验失败。
var ErrVerify = errors.New("httpsig: verification failed")

// Message 是参与签名的请求视图。TargetURI 必须是发送方实际请求的完整 URI（接收方按自身对外地址还原）。
type Message struct {
	Method    string
	TargetURI *url.URL
	Header    http.Header
}

// Param 是一个签名参数，值为 int64 或 string。
type Param struct {
	Name  string
	Value any
}

// Signature 是 Signature-Input 与 Signature 中同一标签对应的一组签名。
type Signature struct {
	// Label 是签名标签，如 sig1。
	Label string
	// Components 是按顺序覆盖的组件标识。
	Components []string
	// Params 是按出现顺序保存的签名参数。
	Params []Param
	// Value 是签名字节。
	Value []byte
}

// Int 返回名为 name 的整数参数。
func (s Signature) Int(name string) (int64, bool) {
	for _, p := range s.Params {
		if p.Name == name {
			v, ok := p.Value.(int64)
			return v, ok
		}
	}
	return 0, false
}

// String 返回名为 name 的字符串参数。
func (s Signature) String(name string) (string, bool) {
	for _, p := range s.Params {
		if p.Name == name {
			v, ok := p.Value.(string)
			return v, ok
		}
	}
	return "", false
}

// ContentDigest 计算 RFC 9530 sha-256 Content-Digest 字段值。
func ContentDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
}

// VerifyContentDigest 校验 Content-Digest 字段中的 sha-256 成员与 body 一致；其他算法成员被忽略。
func VerifyContentDigest(fieldValue string, body []byte) error {
	members, err := parseDictionary(fieldValue)
	if err != nil {
		return err
	}
	for _, m := range members {
		if m.key != "sha-256" {
			continue
		}
		got, ok := m.item.([]byte)
		if !ok {
			return fmt.Errorf("%w: sha-256 member is not a byte sequence", ErrMalformed)
		}
		want := sha256.Sum256(body)
		if subtle.ConstantTimeCompare(got, want[:]) != 1 {
			return fmt.Errorf("%w: content digest mismatch", ErrVerify)
		}
		return nil
	}
	return fmt.Errorf("%w: content digest has no sha-256 member", ErrVerify)
}

// SignatureBase 按 RFC 9421 第 2.5 节构造签名基：每个组件一行，以 LF 分隔，最后一行为 @signature-params，末尾不加换行。
func SignatureBase(msg Message, components []string, params []Param) (string, error) {
	var b strings.Builder
	seen := make(map[string]bool, len(components))
	for _, c := range components {
		if seen[c] {
			return "", fmt.Errorf("%w: duplicate component %q", ErrMalformed, c)
		}
		seen[c] = true
		v, err := componentValue(msg, c)
		if err != nil {
			return "", err
		}
		b.WriteString(serializeString(c))
		b.WriteString(": ")
		b.WriteString(v)
		b.WriteByte('\n')
	}
	b.WriteString(`"@signature-params": `)
	b.WriteString(serializeSignatureParams(components, params))
	return b.String(), nil
}

// Sign 用 ed25519 私钥签名，返回 Signature-Input 与 Signature 字段值。
func Sign(msg Message, label string, components []string, params []Param, key ed25519.PrivateKey) (sigInput, sig string, err error) {
	if !validKey(label) {
		return "", "", fmt.Errorf("%w: invalid label %q", ErrMalformed, label)
	}
	base, err := SignatureBase(msg, components, params)
	if err != nil {
		return "", "", err
	}
	value := ed25519.Sign(key, []byte(base))
	return label + "=" + serializeSignatureParams(components, params),
		label + "=:" + base64.StdEncoding.EncodeToString(value) + ":", nil
}

// Parse 解析 Signature-Input 与 Signature 字段，按标签配对返回全部签名。
func Parse(sigInput, sig string) ([]Signature, error) {
	inputs, err := parseDictionary(sigInput)
	if err != nil {
		return nil, err
	}
	values, err := parseDictionary(sig)
	if err != nil {
		return nil, err
	}
	byLabel := make(map[string][]byte, len(values))
	for _, v := range values {
		raw, ok := v.item.([]byte)
		if !ok {
			return nil, fmt.Errorf("%w: signature %q is not a byte sequence", ErrMalformed, v.key)
		}
		byLabel[v.key] = raw
	}
	out := make([]Signature, 0, len(inputs))
	for _, in := range inputs {
		list, ok := in.item.(innerList)
		if !ok {
			return nil, fmt.Errorf("%w: signature input %q is not an inner list", ErrMalformed, in.key)
		}
		value, ok := byLabel[in.key]
		if !ok {
			return nil, fmt.Errorf("%w: signature %q has no value", ErrMalformed, in.key)
		}
		out = append(out, Signature{Label: in.key, Components: list.items, Params: in.params, Value: value})
	}
	return out, nil
}

// VerifyEd25519 重建签名基并用公钥验签。
func VerifyEd25519(msg Message, s Signature, pub ed25519.PublicKey) error {
	base, err := SignatureBase(msg, s.Components, s.Params)
	if err != nil {
		return err
	}
	if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(pub, []byte(base), s.Value) {
		return fmt.Errorf("%w: ed25519 signature mismatch", ErrVerify)
	}
	return nil
}

func componentValue(msg Message, name string) (string, error) {
	if !strings.HasPrefix(name, "@") {
		if name != strings.ToLower(name) || name == "" {
			return "", fmt.Errorf("%w: field component %q must be lowercase", ErrMalformed, name)
		}
		values := msg.Header.Values(name)
		if len(values) == 0 {
			return "", fmt.Errorf("%w: covered field %q missing", ErrVerify, name)
		}
		trimmed := make([]string, len(values))
		for i, v := range values {
			trimmed[i] = strings.TrimSpace(v)
		}
		return strings.Join(trimmed, ", "), nil
	}
	u := msg.TargetURI
	if u == nil {
		return "", fmt.Errorf("%w: target uri missing", ErrMalformed)
	}
	switch name {
	case "@method":
		return strings.ToUpper(msg.Method), nil
	case "@target-uri":
		return u.String(), nil
	case "@authority":
		return authority(u), nil
	case "@scheme":
		return strings.ToLower(u.Scheme), nil
	case "@path":
		p := u.EscapedPath()
		if p == "" {
			p = "/"
		}
		return p, nil
	case "@query":
		return "?" + u.RawQuery, nil
	default:
		return "", fmt.Errorf("%w: unsupported derived component %q", ErrMalformed, name)
	}
}

// authority 返回小写主机名，并省略与协议默认端口相同的端口（RFC 9421 第 2.2.3 节）。
func authority(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" || (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		if strings.Contains(host, ":") {
			return "[" + host + "]"
		}
		return host
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return host + ":" + port
}

func serializeSignatureParams(components []string, params []Param) string {
	var b strings.Builder
	b.WriteByte('(')
	for i, c := range components {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(serializeString(c))
	}
	b.WriteByte(')')
	for _, p := range params {
		b.WriteByte(';')
		b.WriteString(p.Name)
		switch v := p.Value.(type) {
		case int64:
			b.WriteByte('=')
			b.WriteString(strconv.FormatInt(v, 10))
		case string:
			b.WriteByte('=')
			b.WriteString(serializeString(v))
		}
	}
	return b.String()
}

func serializeString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := range len(s) {
		if s[i] == '"' || s[i] == '\\' {
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	b.WriteByte('"')
	return b.String()
}

// --- RFC 8941 结构化字段的最小解析器：只覆盖签名与摘要字段需要的语法。 ---

type innerList struct {
	items []string
}

type member struct {
	key    string
	item   any // []byte、innerList、int64、string
	params []Param
}

type parser struct {
	s   string
	pos int
}

func parseDictionary(s string) ([]member, error) {
	p := &parser{s: strings.TrimSpace(s)}
	var out []member
	seen := map[string]bool{}
	for p.pos < len(p.s) {
		key, err := p.key()
		if err != nil {
			return nil, err
		}
		if seen[key] {
			return nil, fmt.Errorf("%w: duplicate dictionary key %q", ErrMalformed, key)
		}
		seen[key] = true
		if !p.consume('=') {
			return nil, fmt.Errorf("%w: dictionary member %q has no value", ErrMalformed, key)
		}
		var item any
		if p.peek() == '(' {
			item, err = p.innerList()
		} else {
			item, err = p.bareItem()
		}
		if err != nil {
			return nil, err
		}
		params, err := p.params()
		if err != nil {
			return nil, err
		}
		out = append(out, member{key: key, item: item, params: params})
		p.skipOWS()
		if p.pos >= len(p.s) {
			break
		}
		if !p.consume(',') {
			return nil, fmt.Errorf("%w: expected ',' at %d", ErrMalformed, p.pos)
		}
		p.skipOWS()
		if p.pos >= len(p.s) {
			return nil, fmt.Errorf("%w: trailing comma", ErrMalformed)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: empty dictionary", ErrMalformed)
	}
	return out, nil
}

func (p *parser) peek() byte {
	if p.pos >= len(p.s) {
		return 0
	}
	return p.s[p.pos]
}

func (p *parser) consume(c byte) bool {
	if p.peek() == c {
		p.pos++
		return true
	}
	return false
}

func (p *parser) skipOWS() {
	for p.pos < len(p.s) && (p.s[p.pos] == ' ' || p.s[p.pos] == '\t') {
		p.pos++
	}
}

func validKey(k string) bool {
	if k == "" || (k[0] != '*' && (k[0] < 'a' || k[0] > 'z')) {
		return false
	}
	for i := range len(k) {
		c := k[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '-' && c != '.' && c != '*' {
			return false
		}
	}
	return true
}

func (p *parser) key() (string, error) {
	start := p.pos
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' || c == '*' {
			p.pos++
			continue
		}
		break
	}
	k := p.s[start:p.pos]
	if !validKey(k) {
		return "", fmt.Errorf("%w: invalid key at %d", ErrMalformed, start)
	}
	return k, nil
}

func (p *parser) innerList() (innerList, error) {
	p.pos++ // '('
	var items []string
	for {
		for p.peek() == ' ' {
			p.pos++
		}
		if p.consume(')') {
			return innerList{items: items}, nil
		}
		if len(items) > 0 && p.s[p.pos-1] != ' ' {
			return innerList{}, fmt.Errorf("%w: inner list items must be space separated", ErrMalformed)
		}
		v, err := p.bareItem()
		if err != nil {
			return innerList{}, err
		}
		s, ok := v.(string)
		if !ok || p.peek() == ';' {
			return innerList{}, fmt.Errorf("%w: only plain string components are supported", ErrMalformed)
		}
		items = append(items, s)
		if p.pos >= len(p.s) {
			return innerList{}, fmt.Errorf("%w: unterminated inner list", ErrMalformed)
		}
	}
}

func (p *parser) params() ([]Param, error) {
	var out []Param
	for p.consume(';') {
		for p.peek() == ' ' {
			p.pos++
		}
		name, err := p.key()
		if err != nil {
			return nil, err
		}
		var value any = true
		if p.consume('=') {
			value, err = p.bareItem()
			if err != nil {
				return nil, err
			}
		}
		for _, existing := range out {
			if existing.Name == name {
				return nil, fmt.Errorf("%w: duplicate parameter %q", ErrMalformed, name)
			}
		}
		switch value.(type) {
		case int64, string:
			out = append(out, Param{Name: name, Value: value})
		default:
			return nil, fmt.Errorf("%w: unsupported parameter value for %q", ErrMalformed, name)
		}
	}
	return out, nil
}

func (p *parser) bareItem() (any, error) {
	switch c := p.peek(); {
	case c == '"':
		return p.sfString()
	case c == ':':
		return p.byteSequence()
	case c == '-' || (c >= '0' && c <= '9'):
		return p.integer()
	default:
		return nil, fmt.Errorf("%w: unsupported item at %d", ErrMalformed, p.pos)
	}
}

func (p *parser) sfString() (string, error) {
	p.pos++ // '"'
	var b strings.Builder
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		p.pos++
		switch {
		case c == '\\':
			if p.pos >= len(p.s) || (p.s[p.pos] != '"' && p.s[p.pos] != '\\') {
				return "", fmt.Errorf("%w: invalid escape", ErrMalformed)
			}
			b.WriteByte(p.s[p.pos])
			p.pos++
		case c == '"':
			return b.String(), nil
		case c < 0x20 || c > 0x7e:
			return "", fmt.Errorf("%w: invalid string character", ErrMalformed)
		default:
			b.WriteByte(c)
		}
	}
	return "", fmt.Errorf("%w: unterminated string", ErrMalformed)
}

func (p *parser) byteSequence() ([]byte, error) {
	p.pos++ // ':'
	end := strings.IndexByte(p.s[p.pos:], ':')
	if end < 0 {
		return nil, fmt.Errorf("%w: unterminated byte sequence", ErrMalformed)
	}
	raw := p.s[p.pos : p.pos+end]
	p.pos += end + 1
	out, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid base64: %w", ErrMalformed, err)
	}
	return out, nil
}

func (p *parser) integer() (int64, error) {
	start := p.pos
	if p.peek() == '-' {
		p.pos++
	}
	for p.pos < len(p.s) && p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
		p.pos++
	}
	if p.pos < len(p.s) && p.s[p.pos] == '.' {
		return 0, fmt.Errorf("%w: decimals are not supported", ErrMalformed)
	}
	digits := p.s[start:p.pos]
	if len(strings.TrimPrefix(digits, "-")) == 0 || len(strings.TrimPrefix(digits, "-")) > 15 {
		return 0, fmt.Errorf("%w: invalid integer", ErrMalformed)
	}
	return strconv.ParseInt(digits, 10, 64)
}
