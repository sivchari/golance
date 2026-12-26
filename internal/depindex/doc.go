// Package depindex records the method sets of the package-level types of the
// packages in the import graph that the facts index does not cover: module
// dependencies and the standard library. It answers which of them implement an
// interface, and which of their interfaces a type implements, as gopls does
// over its own per-package method-set indexes.
//
// The packages are parsed, not type-checked, which keeps building the index
// to about a second and its retained size to a few megabytes for a closure of
// thousands of packages. Signatures are compared by the canonical rendering
// of internal/index.CanonicalSignature, produced here from syntax; one
// mentioning type parameters is unified with the other side's (see
// internal/sigmatch). Where syntax alone does not determine a type (an array
// length that is a constant expression, a dot import) the method matches any
// signature of the same name and shape, so such a type is reported rather
// than missed.
package depindex
