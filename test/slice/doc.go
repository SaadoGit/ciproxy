// Package slice is the vertical-slice proof of milestone M1 (U1.10): a real
// git repository with unpushed commits, a real hub over real HTTP on a real
// SQLite file, a protocol-level fake worker speaking internal/wire, and the
// crash windows (a lost dispatch reply across a restart, a hub restart in the
// middle of a lease). It runs before the contracts freeze at checkpoint C1.
//
// Everything lives in the tests; the fake worker is test code and no
// production package imports this one.
package slice
