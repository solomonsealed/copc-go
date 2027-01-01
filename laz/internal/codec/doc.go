// Package codec is LASzip's point codec: the arithmetic coder and the item
// coders of every version. It is a fork of golaz v0.2.2 (internal/laz) by Massimo
// Federico Bonfigli, itself a port of LASzip by rapidlasso GmbH, both under the
// Apache License 2.0; see LICENSE here and NOTICE at the root of the repository.
//
// The fork adds what copc-go needs and golaz keeps internal: chunks decoded and
// encoded from and to bytes (chunk.go), and readers of its own for the point
// formats, which decode those with layers one layer at a time (layeredreader.go,
// pointwisereader.go). golaz's file-level orchestrators and its
// file streams are gone, replaced by package laz. DECISIONS.md records why, and
// the evidence that the codec matches LASzip byte for byte.
package codec
