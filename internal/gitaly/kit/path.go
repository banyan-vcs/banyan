package kit

import (
	"sort"
	"strconv"
	"strings"

	"github.com/banyan-vcs/banyan/internal/model"
)

// splitPath splits a slash path into clean segments.
func SplitPath(p string) []string {
	var out []string
	for _, seg := range strings.Split(strings.Trim(p, "/"), "/") {
		if seg != "" && seg != "." {
			out = append(out, seg)
		}
	}
	return out
}

// modeValue converts the octal tree mode ("100644") to its numeric form.
func ModeValue(mode string) int32 {
	v, err := strconv.ParseInt(mode, 8, 32)
	if err != nil {
		return 0
	}
	return int32(v)
}

func parseModeOctal(mode string) (int64, bool) {
	var v int64
	for _, c := range mode {
		if c < '0' || c > '7' {
			return 0, false
		}
		v = v*8 + int64(c-'0')
	}
	return v, true
}

// parseMode turns a tree-entry mode ("100644") into its integer form.
func ParseMode(mode string) int64 {
	v, _ := strconv.ParseInt(mode, 8, 64)
	return v
}

// SortedOIDs renders a deterministic order over an OID set.
func SortedOIDs(set map[model.OID]bool) []model.OID {
	out := make([]model.OID, 0, len(set))
	for oid := range set {
		out = append(out, oid)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// globMatch implements '*'/'?'/'**' with '*' crossing '/' (FNM_PATHNAME off).
func GlobMatch(pattern, name string) bool {
	px, nx := 0, 0
	starPx, starNx := -1, -1
	for nx < len(name) || px < len(pattern) {
		if px < len(pattern) {
			switch pattern[px] {
			case '*':
				starPx, starNx = px, nx
				px++
				continue
			case '?':
				if nx < len(name) {
					px++
					nx++
					continue
				}
			default:
				if nx < len(name) && name[nx] == pattern[px] {
					px++
					nx++
					continue
				}
			}
		}
		if starPx >= 0 && starNx < len(name) {
			starNx++
			px, nx = starPx+1, starNx
			continue
		}
		return false
	}
	return true
}
