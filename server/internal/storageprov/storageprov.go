// Package storageprov defines the provider contract for cloud storage accounts.
// The Settings → Storage module is provider-agnostic: each netdisk implements
// Provider, registers itself in the HTTP layer, and describes its credential
// form via Descriptor so the UI can render new providers without hardcoding.
package storageprov

import "context"

// Field describes one credential input rendered by the storage account form.
type Field struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Type        string `json:"type"` // "text" | "password" | "textarea"
	Placeholder string `json:"placeholder,omitempty"`
	Hint        string `json:"hint,omitempty"`
	Required    bool   `json:"required"`
	Secret      bool   `json:"secret"`
}

// Descriptor is the public metadata of a storage provider.
type Descriptor struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Fields  []Field `json:"fields"`
	Help    string  `json:"help,omitempty"`
	QRLogin bool    `json:"qr_login,omitempty"`
}

// AccountInfo is the identity returned by a successful credential check.
type AccountInfo struct {
	UserID   string
	UserName string
}

// ErrorKind is the provider-neutral failure class mapped to HTTP/i18n errors.
type ErrorKind string

const (
	KindInvalidCredentials ErrorKind = "invalid_credentials"
	KindRiskControl        ErrorKind = "risk_control"
	KindShareInvalid       ErrorKind = "share_invalid"
	KindUpstream           ErrorKind = "upstream"
)

// Error is a classified provider failure.
type Error struct {
	Kind    ErrorKind
	Message string
}

func (e *Error) Error() string { return e.Message }

// Provider is implemented by each netdisk integration.
type Provider interface {
	Descriptor() Descriptor
	// Normalize validates and canonicalizes submitted credentials before they
	// are encrypted and stored. It must not perform network I/O.
	Normalize(credentials map[string]string) (map[string]string, error)
	// Validate checks credentials against the provider and returns the account
	// identity shown in Settings.
	Validate(ctx context.Context, credentials map[string]string, userAgent string) (AccountInfo, error)
}

// QRStart is the public payload of a newly created QR login session.
type QRStart struct {
	ID        string
	Image     string
	ExpiresIn int
}

// QRPoll is the state of a QR login session. Credentials is set once Status is
// "confirmed".
type QRPoll struct {
	Status      string // waiting | confirmed | expired | failed
	Message     string
	Credentials map[string]string
}

// QRLoginProvider is implemented by providers that support QR code login.
type QRLoginProvider interface {
	StartQRLogin(ctx context.Context) (QRStart, error)
	PollQRLogin(ctx context.Context, loginID string) (QRPoll, error)
	CancelQRLogin(loginID string)
}

// Registry holds the available providers in display order.
type Registry struct {
	order     []string
	providers map[string]Provider
}

func NewRegistry() *Registry {
	return &Registry{providers: map[string]Provider{}}
}

func (r *Registry) Register(p Provider) {
	id := p.Descriptor().ID
	if _, exists := r.providers[id]; !exists {
		r.order = append(r.order, id)
	}
	r.providers[id] = p
}

func (r *Registry) Get(id string) (Provider, bool) {
	if r == nil {
		return nil, false
	}
	p, ok := r.providers[id]
	return p, ok
}

func (r *Registry) List() []Descriptor {
	if r == nil {
		return []Descriptor{}
	}
	out := make([]Descriptor, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, r.providers[id].Descriptor())
	}
	return out
}
