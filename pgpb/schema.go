package pgpb

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// WithSchema scopes all pools, bridge channels and internal locks to name.
// Without this option, PGPB_SCHEMA defaults to the URL's search path.
// Invalid explicit names fail at Bootstrap.
func WithSchema(name string) Option {
	return func(c *pgConfig) { c.schema, c.schemaSet = name, true }
}

func validPGIdentifier(name string) bool {
	return len(name) > 0 && len(name) <= 63 && utf8.ValidString(name) && !strings.ContainsRune(name, 0)
}

func (c pgConfig) schemaURL(raw string) (string, error) {
	if c.schema == "" && !c.schemaSet {
		return raw, nil
	}
	if !validPGIdentifier(c.schema) {
		return "", errors.New("pgpb: schema must be 1 to 63 UTF-8 bytes without NUL")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("pgpb: invalid connection URL")
	}
	q := u.Query()
	q.Set("search_path", pgx.Identifier{c.schema}.Sanitize())
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// LISTEN names are database-wide and limited to 63 bytes. Even a direct
// channel (up to 28 bytes) fits with this identifier-safe suffix.
func schemaSuffix(name string) string {
	if name == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(name))
	return fmt.Sprintf("_%x", sum[:16])
}
