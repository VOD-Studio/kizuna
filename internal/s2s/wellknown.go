package s2s

import (
	"encoding/base64"
	"time"

	"github.com/VOD-Studio/kizuna/internal/keys"
	"github.com/VOD-Studio/kizuna/internal/protocol"
)

// BuildWellKnown 生成本服务器的 well-known 文档。
func BuildWellKnown(domain, publicURL string, km *keys.Manager, capabilities []string, now time.Time) protocol.WellKnown {
	published := km.Published(now)
	wk := protocol.WellKnown{
		Server:           domain,
		ProtocolVersions: []string{protocol.Version},
		Endpoints:        map[string]string{protocol.Version: publicURL + protocol.PathPrefix},
		Capabilities:     append([]string{}, capabilities...),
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
