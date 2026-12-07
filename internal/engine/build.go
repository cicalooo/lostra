// Package engine starts, attaches to and stops a Basalt server.
package engine

import (
	"fmt"
	"strings"

	"lostra/internal/basalt"
)

// Build describes one Basalt engine build: which packs it can load. The HTTP
// API, the Python server and the config format are the same for every build.
type Build struct {
	ID          string
	Description string
	// Required sections every compatible pack must have.
	Required []string
	// Refused sections whose presence means the pack targets another build
	// (only checked when none of RequireOneOf is present).
	Refused []string
	// RequireOneOf: at least one of these must be present (empty = no check).
	RequireOneOf []string
}

var baseSections = []string{"dense", "dense.index", "experts", "experts.layout", "gguf", "meta"}

// Builds is the registry of known engine builds.
var Builds = map[string]Build{
	"sm86": {
		ID:           "sm86",
		Description:  "Ampere (RTX 30xx) via giocom/basalt-3060X2 sm86-rtx3060 port",
		Required:     baseSections,
		RequireOneOf: []string{"hc8"},
		Refused:      []string{"hc_fp8", "dense_i8", "head_i8"},
	},
	"sm120": {
		ID:          "sm120",
		Description: "Blackwell (RTX 50xx) via upstream jesdga95/basalt",
		Required:    baseSections,
	},
}

// LookupBuild returns a known build.
func LookupBuild(id string) (Build, error) {
	b, ok := Builds[id]
	if !ok {
		ids := make([]string, 0, len(Builds))
		for k := range Builds {
			ids = append(ids, k)
		}
		return Build{}, fmt.Errorf("unknown engine build %q (known: %s)", id, strings.Join(ids, ", "))
	}
	return b, nil
}

// PackReport is the outcome of checking a pack against a build.
type PackReport struct {
	Header     basalt.PackHeader
	Compatible bool
	Reasons    []string
	Warnings   []string
}

// CheckPack checks a parsed pack header against the build.
func (b Build) CheckPack(h basalt.PackHeader) PackReport {
	r := PackReport{Header: h}
	var missing []string
	for _, s := range b.Required {
		if !h.Has(s) {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		r.Reasons = append(r.Reasons, "missing required sections: "+strings.Join(missing, ", "))
	}
	if len(b.RequireOneOf) > 0 {
		have := false
		for _, s := range b.RequireOneOf {
			have = have || h.Has(s)
		}
		var refused []string
		for _, s := range b.Refused {
			if h.Has(s) {
				refused = append(refused, s)
			}
		}
		switch {
		case !have && len(refused) > 0:
			r.Reasons = append(r.Reasons, fmt.Sprintf("pack targets another build: no %s, has %s",
				strings.Join(b.RequireOneOf, "/"), strings.Join(refused, ", ")))
		case !have:
			r.Reasons = append(r.Reasons, "missing section "+strings.Join(b.RequireOneOf, "/")+" required by build "+b.ID)
		case len(refused) > 0:
			r.Warnings = append(r.Warnings, "extra sections ignored by this build: "+strings.Join(refused, ", "))
		}
	}
	if !h.Has("vision/mmproj") {
		r.Warnings = append(r.Warnings, "no vision/mmproj section (text-only pack)")
	}
	r.Compatible = len(r.Reasons) == 0
	return r
}
