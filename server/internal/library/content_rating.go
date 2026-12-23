package library

import (
	"strconv"
	"strings"
	"unicode"

	"github.com/movieclaw/movieclaw/server/internal/auth"
)

// ratingAges mirrors services/library/content_rating.py::_RATING_AGES.
var ratingAges = map[string]int{
	"G":        0,
	"PG":       8,
	"PG-13":    13,
	"R":        17,
	"NC-17":    18,
	"TV-Y":     0,
	"TV-Y7":    7,
	"TV-Y7-FV": 7,
	"TV-G":     0,
	"TV-PG":    8,
	"TV-14":    14,
	"TV-MA":    17,
	"U":        0,
	"UC":       0,
	"12A":      12,
	"15":       15,
	"18":       18,
	"R18":      18,
	"TP":       0,
	"T":        0,
	"PG12":     12,
	"R15+":     15,
	"R18+":     18,
	"ALL":      0,
	"19":       19,
	"M":        15,
	"MA15+":    15,
	"R18+AU":   18,
	"X18+":     18,
}

// RatingAge converts a certification string to an age floor. Unknown strings
// return nil (never guess).
func RatingAge(raw *string) *int {
	if raw == nil || *raw == "" {
		return nil
	}
	key := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, *raw)
	key = strings.ToUpper(key)
	for _, prefix := range []string{"FSK", "KMRB", "CNC", "BBFC"} {
		if strings.HasPrefix(key, prefix) {
			key = strings.TrimPrefix(key, prefix)
			break
		}
	}
	if age, ok := ratingAges[key]; ok {
		v := age
		return &v
	}
	digits := strings.TrimSuffix(key, "+")
	if len(digits) < 1 || len(digits) > 2 {
		return nil
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return nil
		}
	}
	age, err := strconv.Atoi(digits)
	if err != nil || age > 21 {
		return nil
	}
	return &age
}

// RatingsAtOrBelow mirrors content_rating.py::ratings_at_or_below: the raw
// content_rating values allowed for a viewer age ceiling.
func RatingsAtOrBelow(age int) map[string]bool {
	allowed := map[string]bool{}
	for key, value := range ratingAges {
		if value <= age {
			allowed[key] = true
		}
	}
	for n := 0; n <= age; n++ {
		allowed[strconv.Itoa(n)] = true
		allowed[strconv.Itoa(n)+"+"] = true
	}
	return allowed
}

// ContentLimit is a viewer's mandatory certification ceiling.
type ContentLimit struct {
	MaxAge       *int
	AllowUnrated bool
}

// Unrestricted reports whether the viewer has no certification ceiling.
func (c *ContentLimit) Unrestricted() bool {
	return c == nil || c.MaxAge == nil
}

// Allows reports whether one rating string passes the limit (normalized age).
func (c *ContentLimit) Allows(raw *string) bool {
	if c.Unrestricted() {
		return true
	}
	age := RatingAge(raw)
	if age == nil {
		return c.AllowUnrated
	}
	maxAge := 0
	if c.MaxAge != nil {
		maxAge = *c.MaxAge
	}
	return *age <= maxAge
}

// ContentLimitForPrincipal mirrors access.py::content_limit_for.
func ContentLimitForPrincipal(p *auth.Principal) *ContentLimit {
	if p == nil || p.Kind == "admin" || p.Member == nil || p.Member.ContentAgeLimit == nil {
		return nil
	}
	return &ContentLimit{MaxAge: p.Member.ContentAgeLimit, AllowUnrated: p.Member.AllowUnrated}
}
