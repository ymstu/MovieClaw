package httpapi

import (
	"github.com/movieclaw/movieclaw/server/internal/cryptox"
)

func signPushImageToken(secret, rawURL string, exp int64) (string, error) {
	serializer := cryptox.NewURLSafeSerializer(secret, pushImageSalt)
	return serializer.Dumps(map[string]any{"u": rawURL, "exp": exp})
}
