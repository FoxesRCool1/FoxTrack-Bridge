package version

import (
	"strconv"
	"strings"
)

// AppVersion is injected at build time via -ldflags.
var AppVersion = "dev"

// AppBuildVariant is injected at build time. Value is "headless" for headless builds, "" for GUI builds.
var AppBuildVariant = ""

func Normalized(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	if idx := strings.IndexAny(v, "+-"); idx >= 0 {
		v = v[:idx]
	}
	if v == "" {
		return "0.0.0"
	}
	return v
}

// Prerelease returns the part of v after the first "-" and before any "+"
// ("beta.1" for "v2.7.0-beta.1"), or "" for a plain release.
func Prerelease(v string) string {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if idx := strings.Index(v, "+"); idx >= 0 {
		v = v[:idx]
	}
	if idx := strings.Index(v, "-"); idx >= 0 {
		return v[idx+1:]
	}
	return ""
}

// IsPrerelease reports whether v carries a pre-release suffix (-beta.N, -rc.N,
// -dev.<sha>).
func IsPrerelease(v string) bool { return Prerelease(v) != "" }

// IsValid reports whether v parses as a numeric x.y.z version with an optional
// -pre.release suffix. AppVersion defaults to "dev" for source builds, which is
// not a valid version; this lets callers skip update checks instead of
// comparing it as 0.0.0. A "2.7.0-dev.<sha>" build is valid.
func IsValid(v string) bool {
	if strings.TrimSpace(v) == "" {
		return false
	}
	for _, p := range strings.Split(Normalized(v), ".") {
		if _, err := strconv.Atoi(p); err != nil {
			return false
		}
	}
	if raw := strings.TrimPrefix(strings.TrimSpace(v), "v"); strings.Contains(raw, "-") {
		pre := Prerelease(v)
		if pre == "" {
			return false
		}
		for _, id := range strings.Split(pre, ".") {
			if id == "" {
				return false
			}
			for _, c := range id {
				if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-') {
					return false
				}
			}
		}
	}
	return true
}

// Compare orders two versions by semver precedence: the numeric core first,
// then a version with a pre-release sorts below the same core without one
// (2.6.6 < 2.7.0-beta.1 < 2.7.0-rc.1 < 2.7.0). Build metadata ("+...") is
// ignored. Returns -1, 0 or 1.
func Compare(a, b string) int {
	ap := parseParts(Normalized(a))
	bp := parseParts(Normalized(b))
	for i := 0; i < 3; i++ {
		if ap[i] < bp[i] {
			return -1
		}
		if ap[i] > bp[i] {
			return 1
		}
	}
	return comparePre(Prerelease(a), Prerelease(b))
}

// comparePre follows semver 2.0 section 11: no pre-release outranks any
// pre-release; identifiers compare left to right, numeric ones numerically and
// below alphanumeric ones; a longer list wins when all earlier ones are equal.
// Numeric-looking identifiers with leading zeros (a short git sha) are still
// compared numerically, so a dev sha never makes Compare panic or disagree
// with itself.
func comparePre(a, b string) int {
	switch {
	case a == b:
		return 0
	case a == "":
		return 1
	case b == "":
		return -1
	}
	ai, bi := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(ai) && i < len(bi); i++ {
		if c := compareIdent(ai[i], bi[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(ai) < len(bi):
		return -1
	case len(ai) > len(bi):
		return 1
	}
	return 0
}

func compareIdent(a, b string) int {
	an, aerr := strconv.ParseUint(a, 10, 64)
	bn, berr := strconv.ParseUint(b, 10, 64)
	switch {
	case aerr == nil && berr == nil:
		if an < bn {
			return -1
		}
		if an > bn {
			return 1
		}
		return 0
	case aerr == nil:
		return -1
	case berr == nil:
		return 1
	}
	return strings.Compare(a, b)
}

func parseParts(v string) [3]int {
	parts := strings.Split(v, ".")
	var out [3]int
	for i := 0; i < len(out) && i < len(parts); i++ {
		n, err := strconv.Atoi(parts[i])
		if err == nil && n >= 0 {
			out[i] = n
		}
	}
	return out
}
