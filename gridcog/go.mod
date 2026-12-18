module github.com/solomonsealed/copc-go/gridcog

go 1.26

require (
	github.com/solomonsealed/copc-go v0.1.0
	github.com/solomonsealed/geotiff-go v0.1.1
	github.com/solomonsealed/zarr-go v0.3.0
)

require (
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/solomonsealed/geozarr-go v0.1.0 // indirect
	github.com/ulikunitz/xz v0.5.18 // indirect
)

// This module builds against the copc-go beside it. When installed as a
// dependency, Go ignores the replace and uses the copc-go version above.
replace github.com/solomonsealed/copc-go => ../
