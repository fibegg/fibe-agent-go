package types

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

func glbWithPaddedJPEG(width uint16) []byte {
	doc := []byte(`{"asset":{"version":"2.0"},"buffers":[{"byteLength":32}],"bufferViews":[{"buffer":0,"byteLength":32}],"images":[{"bufferView":0,"mimeType":"image/jpeg"}],"meshes":[{}],"nodes":[{}],"scenes":[{"nodes":[0]}]}`)
	for len(doc)%4 != 0 {
		doc = append(doc, ' ')
	}
	data := make([]byte, 20+len(doc)+8+32)
	for i, word := range []uint32{0x46546c67, 2, uint32(len(data)), uint32(len(doc)), 0x4e4f534a} {
		binary.LittleEndian.PutUint32(data[i*4:], word)
	}
	copy(data[20:], doc)
	bin := data[20+len(doc):]
	binary.LittleEndian.PutUint32(bin, 32)
	binary.LittleEndian.PutUint32(bin[4:], 0x004e4942)
	copy(bin[8:], []byte{0xff, 0xd8, 0xff, 0xff, 0xe0, 0, 4, 0, 0, 0xff, 1, 0xff, 0xd1, 0xff, 0xff, 0xc0, 0, 11, 8, 0, 24, byte(width >> 8), byte(width), 1, 1, 17, 0, 0xff, 0xd9})
	return data
}

func TestGLBJPEGMarkerFillAndStandaloneMarkers(t *testing.T) {
	require.NoError(t, CheckGLB(glbWithPaddedJPEG(32)))
	require.NoError(t, CheckGLB(glbWithPaddedJPEG(4096)))
	require.Error(t, CheckGLB(glbWithPaddedJPEG(4097)))
	data := glbWithPaddedJPEG(32)
	data[len(data)-32+17] = 30 // a segment cannot overrun the image
	require.Error(t, CheckGLB(data))
}
