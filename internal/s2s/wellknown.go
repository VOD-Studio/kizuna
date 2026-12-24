package s2s

import (
	"encoding/base64"
	"time"

	"github.com/VOD-Studio/kizuna/internal/keys"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

// BuildWellKnown 生成本服务器的 well-known 文档。
func BuildWellKnown(domain, publicURL string, km *keys.Manager, capabilities []string, now time.Time) protocol.WellKnown {
	return BuildWellKnownWithLimits(domain, publicURL, km, capabilities, nil, now)
}

// BuildWellKnownWithLimits 生成包含上限声明的 well-known 文档（ADR-0011、ADR-0012）。
func BuildWellKnownWithLimits(domain, publicURL string, km *keys.Manager, capabilities []string, limits *protocol.WellKnownLimits, now time.Time) protocol.WellKnown {
	published := km.Published(now)
	wk := protocol.WellKnown{
		Server:           domain,
		ProtocolVersions: []string{protocol.Version},
		Endpoints:        map[string]string{protocol.Version: publicURL + protocol.PathPrefix},
		Capabilities:     append([]string{}, capabilities...),
		Limits:           limits,
		Keys:             make([]protocol.WellKnownKey, 0, len(published)),
	}
	for _, k := range published {
		wk.Keys = append(wk.Keys, protocol.WellKnownKey{
			KID:       k.KID,
			Alg:       keys.AlgEd25519,
			PublicKey: base64.RawURLEncoding.EncodeToString(k.PublicKey),
			Status:    k.Status,
			NotBefore: k.NotBefore,
			ExpiresAt: k.ExpiresAt,
		})
	}
	return wk
}
