// Copyright (c) 2007-2022 rapidlasso GmbH - fast tools to catch reality (Original C++ implementation)
// Copyright (c) 2026 Massimo Federico Bonfigli (Go port and modifications)
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// This file is a Go port of LASzip (https://github.com/LASzip/LASzip).
// Changes: translated from C++ to Go.
//
// Modified for copc-go: forked from golaz v0.2.2 (internal/laz), package
// renamed, streams made concrete, debug tracing and unused helpers removed.
// See NOTICE.

// types.go — native byte order, and the fold macro and size constants ported
// from src/mydefs.hpp.
package codec

import (
	"encoding/binary"
	"math"
)

// IsLittleEndian reports whether the native byte order is little-endian.
var IsLittleEndian = binary.ByteOrder(binary.NativeEndian) == binary.LittleEndian

// ---------------------------------------------------------------------------
// U8_FOLD — C++: #define U8_FOLD(n) (((n) < U8_MIN) ? (n + U8_MAX_PLUS_ONE) :
//
//	(((n) > U8_MAX) ? (n - U8_MAX_PLUS_ONE) : (n)))
//
// ---------------------------------------------------------------------------

func u8Fold(n int) uint8 {
	const (
		u8Min        = 0
		u8Max        = 255
		u8MaxPlusOne = 256
	)
	if n < u8Min {
		return uint8(n + u8MaxPlusOne)
	}
	if n > u8Max {
		return uint8(n - u8MaxPlusOne)
	}
	return uint8(n)
}

func boolU32(b bool) uint32 {
	if b {
		return 1
	}
	return 0
}

// ---------------------------------------------------------------------------
// Size constants ported from C++ #defines
// ---------------------------------------------------------------------------

const (
	U8_MAX          = 255
	U8_MAX_PLUS_ONE = 256
	U16_MAX         = 65535
	U32_MAX         = 0xFFFFFFFF
	I32_MIN         = math.MinInt32
	I32_MAX         = math.MaxInt32
)
