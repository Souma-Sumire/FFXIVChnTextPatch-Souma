package sqpack

import (
	"bytes"
	"github.com/klauspost/compress/flate"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"runtime"
	"sync"
)

const (
	blockPartSize      = 16000
	blockAlignSize     = 128
	textureTypeDXT5    = 5184
	textureTypeB8G8R8A = 5200
	typeBinaryBlock    = 2
	typeTextureBlock   = 4
)

var flateWriterPool = sync.Pool{
	New: func() any {
		w, err := flate.NewWriter(io.Discard, flate.BestSpeed)
		if err != nil {
			panic(err)
		}
		return w
	},
}

// CompressBlock 使用 Raw Deflate（无 zlib 头 / 无 Adler32）压缩。
// 使用 BestSpeed 与池化 Writer 在保证标准 RFC 1951 兼容性的前提下大幅提升吞吐。
func CompressBlock(data []byte) ([]byte, error) {
	buf := bytes.NewBuffer(make([]byte, 0, len(data)/2+64))
	w := flateWriterPool.Get().(*flate.Writer)
	defer flateWriterPool.Put(w)
	w.Reset(buf)
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// alignBlockHeader 复刻旧版头部 128 字节对齐逻辑：
// 小于 128 直接取 128；否则补 128 - (len % 128)（当已对齐时会再加 128）。
func alignBlockHeader(length int) int {
	if length < blockAlignSize {
		return blockAlignSize
	}
	return length + (blockAlignSize - length%blockAlignSize)
}

// BuildBinaryBlock 构建 Type 2 二进制块（EXDF 与 .fdt 字体文件）。
func BuildBinaryBlock(data []byte) ([]byte, error) {
	partCount := int(math.Ceil(float64(len(data)) / float64(blockPartSize)))
	dataHeaderLength := alignBlockHeader(24 + partCount*8)

	header := make([]byte, dataHeaderLength)
	binary.LittleEndian.PutUint32(header[0:], uint32(dataHeaderLength))
	binary.LittleEndian.PutUint32(header[4:], typeBinaryBlock)
	binary.LittleEndian.PutUint32(header[8:], uint32(len(data)))
	binary.LittleEndian.PutUint32(header[12:], 0)
	binary.LittleEndian.PutUint32(header[16:], 0)
	binary.LittleEndian.PutUint32(header[20:], uint32(partCount))

	bodies := make([][]byte, 0, partCount)
	dataOffset := 0
	cursor := 0
	for i := 1; i <= partCount; i++ {
		var part []byte
		if i == partCount {
			part = data[cursor:]
		} else {
			part = data[cursor : cursor+blockPartSize]
		}
		cursor += len(part)
		compr, err := CompressBlock(part)
		if err != nil {
			return nil, err
		}
		paddingSize := blockAlignSize - (len(compr)+16)%blockAlignSize
		blockLen := len(compr) + 16 + paddingSize
		body := make([]byte, blockLen)
		binary.LittleEndian.PutUint32(body[0:], 16)
		binary.LittleEndian.PutUint32(body[4:], 0)
		binary.LittleEndian.PutUint32(body[8:], uint32(len(compr)))
		binary.LittleEndian.PutUint32(body[12:], uint32(len(part)))
		copy(body[16:], compr)
		bodies = append(bodies, body)

		entry := 24 + (i-1)*8
		binary.LittleEndian.PutUint32(header[entry:], uint32(dataOffset))
		binary.LittleEndian.PutUint16(header[entry+4:], uint16(blockLen))
		binary.LittleEndian.PutUint16(header[entry+6:], uint16(len(part)))
		dataOffset += blockLen
	}

	binary.LittleEndian.PutUint32(header[12:], uint32(dataOffset/blockAlignSize))
	binary.LittleEndian.PutUint32(header[16:], uint32(dataOffset/blockAlignSize))

	out := make([]byte, 0, dataHeaderLength+dataOffset)
	out = append(out, header...)
	for _, body := range bodies {
		out = append(out, body...)
	}
	return out, nil
}

// BuildTexBlock 构建 Type 4 纹理块（font*.tex）。
func BuildTexBlock(data []byte) ([]byte, error) {
	if len(data) < 32 {
		return nil, fmt.Errorf("纹理数据过短: %d", len(data))
	}
	mipOffsetIndex := int(int32(binary.LittleEndian.Uint32(data[28:])))
	if mipOffsetIndex < 28 || mipOffsetIndex > len(data) {
		return nil, fmt.Errorf("纹理 mipOffsetIndex 非法: %d", mipOffsetIndex)
	}
	texHeader := data[:mipOffsetIndex]

	textureType := int(binary.LittleEndian.Uint16(texHeader[4:]))
	width := int(binary.LittleEndian.Uint16(texHeader[8:]))
	height := int(binary.LittleEndian.Uint16(texHeader[10:]))
	mipCount := int(binary.LittleEndian.Uint16(texHeader[14:]))
	if mipCount <= 0 {
		return nil, fmt.Errorf("纹理 mipCount 非法: %d", mipCount)
	}
	if mipCount != 1 {
		return nil, fmt.Errorf("当前仅支持单 mipCount 纹理构建: %d", mipCount)
	}

	uncompressedSize := len(data)
	rawMip := len(data) - len(texHeader)
	if rawMip <= 0 {
		return nil, fmt.Errorf("纹理像素数据为空")
	}
	partCount := (rawMip + blockPartSize - 1) / blockPartSize
	dataHeaderLength := alignBlockHeader(24 + mipCount*20 + partCount*2)

	uncompMipSize := width * height
	switch textureType {
	case textureTypeDXT5:
		uncompMipSize = width * height * 2
	case textureTypeB8G8R8A:
		uncompMipSize = width * height * 4
	default:
		if rawMip := len(data) - len(texHeader); rawMip > 0 {
			uncompMipSize = rawMip
		}
	}

	header := make([]byte, dataHeaderLength)
	binary.LittleEndian.PutUint32(header[0:], uint32(dataHeaderLength))
	binary.LittleEndian.PutUint32(header[4:], typeTextureBlock)
	binary.LittleEndian.PutUint32(header[8:], uint32(uncompressedSize))
	binary.LittleEndian.PutUint32(header[12:], 0)
	binary.LittleEndian.PutUint32(header[16:], 0)
	binary.LittleEndian.PutUint32(header[20:], uint32(mipCount))

	bodies := make([][]byte, partCount*mipCount)
	cursor := len(texHeader)
	totalDataOffset := 0
	for o := 0; o < mipCount; o++ {
		entryPos := 24 + o*20
		binary.LittleEndian.PutUint32(header[entryPos:], uint32(mipOffsetIndex))
		lengthPos := entryPos + 4
		binary.LittleEndian.PutUint32(header[lengthPos:], 0)
		binary.LittleEndian.PutUint32(header[entryPos+8:], uint32(uncompMipSize))
		binary.LittleEndian.PutUint32(header[entryPos+12:], 0)
		binary.LittleEndian.PutUint32(header[entryPos+16:], uint32(partCount))

		parts := make([][]byte, partCount)
		for k := 0; k < partCount; k++ {
			if k == partCount-1 {
				parts[k] = data[cursor:]
			} else {
				end := cursor + blockPartSize
				if end > len(data) {
					end = len(data)
				}
				parts[k] = data[cursor:end]
			}
			cursor += len(parts[k])
		}

		mipBodies := bodies[o*partCount : (o+1)*partCount]
		if err := compressPartsParallel(parts, mipBodies); err != nil {
			return nil, err
		}

		dataOffset := 0
		sizeTablePos := 24 + mipCount*20 + o*partCount*2
		for k := 0; k < partCount; k++ {
			blockLen := len(mipBodies[k])
			binary.LittleEndian.PutUint16(header[sizeTablePos:], uint16(blockLen))
			sizeTablePos += 2
			dataOffset += blockLen
		}

		binary.LittleEndian.PutUint32(header[12:], uint32(dataOffset/blockAlignSize))
		binary.LittleEndian.PutUint32(header[16:], uint32(dataOffset/blockAlignSize))
		binary.LittleEndian.PutUint32(header[lengthPos:], uint32(dataOffset+len(texHeader)))
		totalDataOffset += dataOffset
	}

	out := make([]byte, 0, dataHeaderLength+len(texHeader)+totalDataOffset+blockAlignSize)
	out = append(out, header...)
	out = append(out, texHeader...)
	for _, body := range bodies {
		out = append(out, body...)
	}
	paddingSize := blockAlignSize - len(out)%blockAlignSize
	out = append(out, make([]byte, paddingSize)...)
	return out, nil
}

func buildCompressedPart(part []byte) ([]byte, error) {
	compr, err := CompressBlock(part)
	if err != nil {
		return nil, err
	}
	paddingSize := blockAlignSize - (len(compr)+16)%blockAlignSize
	blockLen := len(compr) + 16 + paddingSize
	body := make([]byte, blockLen)
	binary.LittleEndian.PutUint32(body[0:], 16)
	binary.LittleEndian.PutUint32(body[4:], 0)
	binary.LittleEndian.PutUint32(body[8:], uint32(len(compr)))
	binary.LittleEndian.PutUint32(body[12:], uint32(len(part)))
	copy(body[16:], compr)
	return body, nil
}

func compressPartsParallel(parts [][]byte, dst [][]byte) error {
	workers := runtime.GOMAXPROCS(0)
	if workers < 2 || len(parts) < 8 {
		for i, part := range parts {
			body, err := buildCompressedPart(part)
			if err != nil {
				return err
			}
			dst[i] = body
		}
		return nil
	}
	if workers > len(parts) {
		workers = len(parts)
	}

	var (
		wg       sync.WaitGroup
		firstErr error
		errOnce  sync.Once
	)
	chunk := (len(parts) + workers - 1) / workers
	for w := 0; w < workers; w++ {
		start := w * chunk
		if start >= len(parts) {
			break
		}
		end := start + chunk
		if end > len(parts) {
			end = len(parts)
		}
		wg.Add(1)
		go func(s, e int) {
			defer wg.Done()
			for i := s; i < e; i++ {
				body, err := buildCompressedPart(parts[i])
				if err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}
				dst[i] = body
			}
		}(start, end)
	}
	wg.Wait()
	return firstErr
}
