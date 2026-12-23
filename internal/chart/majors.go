package chart

import (
	"regexp"
	"slices"
	"strconv"

	"github.com/Masterminds/semver/v3"
)

// versionLiteral is a version a range names (2, 2.6, 2.6.1, v3.0.0-rc.1);
// its pre-release, if any, is not read.
var versionLiteral = regexp.MustCompile(`v?([0-9]+)(?:\.([0-9]+))?(?:\.([0-9]+))?`)

// Majors are the release majors the semver range admits, sorted.
// Two kinds of probe, either one counting: per major 0-99 the first and a
// very late version of every minor below 200 and a very late minor, which
// covers the forms a chart source carries (x-ranges, carets, tildes,
// bounds); and every version the range names itself, with the next patch
// and the next minor, which covers exact pins (2.6.1, = 2.6.1), narrow
// bounds (>=2.6.1 <2.6.9, 2.6.1 - 2.6.5), late minors (~2.250) and each
// alternative of a `||` range (3.0.1 || 2.6.0 admits 2 and 3). A probe only
// counts when c admits it, so a probe more never adds a major the range
// does not admit.
func Majors(constraint string) ([]uint64, error) {
	c, err := semver.NewConstraint(constraint)
	if err != nil {
		return nil, err
	}
	var majors []uint64
	add := func(m uint64) {
		if !slices.Contains(majors, m) {
			majors = append(majors, m)
		}
	}
	for _, lit := range versionLiteral.FindAllStringSubmatch(constraint, -1) {
		maj, err1 := strconv.ParseUint(lit[1], 10, 64)
		minor, err2 := parseOrZero(lit[2])
		patch, err3 := parseOrZero(lit[3])
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		for _, v := range []*semver.Version{semver.New(maj, minor, patch, "", ""), semver.New(maj, minor, patch+1, "", ""), semver.New(maj, minor+1, 0, "", "")} {
			if c.Check(v) {
				add(maj)
			}
		}
	}
	for m := range uint64(MaxProbedMajor + 1) {
		if admitsMajor(c, m) {
			add(m)
		}
	}
	slices.Sort(majors)
	return majors, nil
}

// MaxProbedMajor is the last major Majors probes.
const MaxProbedMajor = 99

// AdmitsUnprobedMajor reports a range that admits a version of a major above
// MaxProbedMajor (one it names, or any of major 100): Majors would read its majors short.
func AdmitsUnprobedMajor(c *semver.Constraints, constraint string) bool {
	for _, lit := range versionLiteral.FindAllStringSubmatch(constraint, -1) {
		maj, err := strconv.ParseUint(lit[1], 10, 64)
		if err != nil {
			return true
		}
		if maj <= MaxProbedMajor {
			continue
		}
		minor, err2 := strconv.ParseUint("0"+lit[2], 10, 64)
		patch, err3 := strconv.ParseUint("0"+lit[3], 10, 64)
		if err2 != nil || err3 != nil {
			return true
		}
		for _, v := range []*semver.Version{semver.New(maj, minor, patch, "", ""), semver.New(maj, minor, patch+1, "", ""), semver.New(maj, minor+1, 0, "", "")} {
			if c.Check(v) {
				return true
			}
		}
	}
	return admitsMajor(c, MaxProbedMajor+1)
}

func parseOrZero(s string) (uint64, error) {
	if s == "" {
		return 0, nil
	}
	return strconv.ParseUint(s, 10, 64)
}

// admitsMajor probes the range with release versions of major m: every
// minor's first and a very late patch, and a very late minor.
func admitsMajor(c *semver.Constraints, m uint64) bool {
	const late = 999999
	if c.Check(semver.New(m, late, late, "", "")) {
		return true
	}
	for n := range uint64(200) {
		if c.Check(semver.New(m, n, 0, "", "")) || c.Check(semver.New(m, n, late, "", "")) {
			return true
		}
	}
	return false
}
