package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// inputHashVersion prefixes every input hash; bump it to invalidate all
// cached results at once.
const inputHashVersion = "v2"

// canonicalJSON is the canonical form of an effective job: encoding/json with
// struct fields in declaration order, map keys sorted, StringList always a
// list, Duration as its Go string ("30m0s"), no insignificant whitespace.
// Anything that changes this output changes every cache key.
func canonicalJSON(j Job) []byte {
	b, err := json.Marshal(j)
	if err != nil {
		// Job holds only strings, bools, slices, maps and structs of those.
		panic("manifest: cannot marshal job: " + err.Error())
	}
	return b
}

// JobHash returns the lowercase hex sha256 of the canonical JSON of an
// effective job (defaults already merged, as Expand returns it).
func JobHash(j Job) string {
	sum := sha256.Sum256(canonicalJSON(j))
	return hex.EncodeToString(sum[:])
}

// InputHash is the result-cache key of DESIGN §4.5: the lowercase hex sha256 of
//
//	"v2" 0x00 project 0x00 job 0x00 jobHash 0x00 scopedTree
//
// where 0x00 is a single NUL byte, jobHash is the 64-character hex of JobHash,
// and there is no trailing NUL. Project and job names cannot contain NUL
// (manifest validation), so no two distinct inputs share a byte string.
func InputHash(project, job, jobHash, scopedTree string) string {
	h := sha256.New()
	for i, part := range []string{inputHashVersion, project, job, jobHash, scopedTree} {
		if i > 0 {
			h.Write([]byte{0})
		}
		h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Cacheable reports whether a green result of the effective job may be cached.
func Cacheable(j Job) bool {
	return j.Dedupe != nil && *j.Dedupe && j.Retry != RetryNever
}
