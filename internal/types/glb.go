package types

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"regexp"
)

const glbErrorMessage = "Expected a self-contained GLB 2.0 within preview limits"

var bannedGlbExtRe = regexp.MustCompile(`(?i)compression|basisu|instancing|webp`)

type glbAsset struct {
	Version string `json:"version"`
}

type glbBuffer struct {
	URI        *string `json:"uri"`
	ByteLength int     `json:"byteLength"`
}

type glbAccessor struct {
	// JSON 3, 3.0 and 3e0 all represent the same count in the browser.
	Count  *float64 `json:"count"`
	Sparse any      `json:"sparse"`
}

type glbBufferView struct {
	Buffer     *int `json:"buffer"`
	ByteOffset *int `json:"byteOffset"`
	ByteLength *int `json:"byteLength"`
}

type glbImage struct {
	URI        *string `json:"uri"`
	BufferView *int    `json:"bufferView"`
	MimeType   string  `json:"mimeType"`
}

type glbNode struct {
	Children []int `json:"children"`
}

type glbScene struct {
	Nodes []int `json:"nodes"`
}

type glbModel struct {
	Asset              glbAsset        `json:"asset"`
	Buffers            []glbBuffer     `json:"buffers"`
	BufferViews        []glbBufferView `json:"bufferViews"`
	Accessors          []glbAccessor   `json:"accessors"`
	Images             []glbImage      `json:"images"`
	Nodes              []glbNode       `json:"nodes"`
	Meshes             []any           `json:"meshes"`
	Scenes             []glbScene      `json:"scenes"`
	ExtensionsRequired []string        `json:"extensionsRequired"`
	ExtensionsUsed     []string        `json:"extensionsUsed"`
}

// CheckGLB validates a self-contained GLB 2.0 binary against all safety and preview limits in shared/glb.ts.
func CheckGLB(bytes []byte) error {
	fail := func() error { return errors.New(glbErrorMessage) }

	if len(bytes) < 32 || len(bytes) > 20*1024*1024 {
		return fail()
	}
	if binary.LittleEndian.Uint32(bytes[0:4]) != 0x46546c67 ||
		binary.LittleEndian.Uint32(bytes[4:8]) != 2 ||
		int(binary.LittleEndian.Uint32(bytes[8:12])) != len(bytes) ||
		binary.LittleEndian.Uint32(bytes[16:20]) != 0x4e4f534a {
		return fail()
	}

	jsonLen := int(binary.LittleEndian.Uint32(bytes[12:16]))
	jsonEnd := 20 + jsonLen
	if jsonLen <= 0 || jsonEnd%4 != 0 || jsonEnd+8 > len(bytes) {
		return fail()
	}
	binLen := int(binary.LittleEndian.Uint32(bytes[jsonEnd : jsonEnd+4]))
	binType := binary.LittleEndian.Uint32(bytes[jsonEnd+4 : jsonEnd+8])
	if binType != 0x004e4942 || jsonEnd+8+binLen != len(bytes) {
		return fail()
	}

	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(bytes[20:jsonEnd], &rawMap); err != nil {
		return fail()
	}
	// model.nodes?.length <= 4096 requires nodes array to be present in shared/glb.ts
	if _, hasNodes := rawMap["nodes"]; !hasNodes {
		return fail()
	}

	var model glbModel
	if err := json.Unmarshal(bytes[20:jsonEnd], &model); err != nil {
		return fail()
	}

	if model.Asset.Version != "2.0" {
		return fail()
	}
	if len(model.Buffers) != 1 || model.Buffers[0].URI != nil || model.Buffers[0].ByteLength < 0 || model.Buffers[0].ByteLength > binLen {
		return fail()
	}
	if len(model.ExtensionsRequired) != 0 {
		return fail()
	}
	for _, ext := range model.ExtensionsUsed {
		if bannedGlbExtRe.MatchString(ext) {
			return fail()
		}
	}

	totalAccessors := int64(0)
	for _, acc := range model.Accessors {
		if acc.Count == nil || *acc.Count <= 0 || *acc.Count > 6_000_000 || math.Trunc(*acc.Count) != *acc.Count || acc.Sparse != nil {
			return fail()
		}
		totalAccessors += int64(*acc.Count)
	}
	if totalAccessors > 6_000_000 || len(model.Nodes) > 4096 || len(model.Meshes) == 0 {
		return fail()
	}

	totalPixels := int64(0)
	for _, img := range model.Images {
		if img.URI != nil || img.BufferView == nil || *img.BufferView < 0 || *img.BufferView >= len(model.BufferViews) {
			return fail()
		}
		bv := model.BufferViews[*img.BufferView]
		if bv.Buffer == nil || *bv.Buffer != 0 || bv.ByteLength == nil || *bv.ByteLength < 24 {
			return fail()
		}
		offset := 0
		if bv.ByteOffset != nil {
			if *bv.ByteOffset < 0 {
				return fail()
			}
			offset = *bv.ByteOffset
		}
		if offset > binLen || *bv.ByteLength > binLen-offset {
			return fail()
		}
		start := jsonEnd + 8 + offset
		end := start + *bv.ByteLength

		var width, height int
		if img.MimeType == "image/png" && binary.BigEndian.Uint32(bytes[start:start+4]) == 0x89504e47 {
			width = int(binary.BigEndian.Uint32(bytes[start+16 : start+20]))
			height = int(binary.BigEndian.Uint32(bytes[start+20 : start+24]))
		} else if img.MimeType == "image/jpeg" && binary.BigEndian.Uint16(bytes[start:start+2]) == 0xffd8 {
			for pos := start + 2; pos < end && bytes[pos] == 0xff; {
				// Skip JPEG fill bytes. Standalone markers have no length.
				for pos < end && bytes[pos] == 0xff {
					pos++
				}
				if pos >= end {
					break
				}
				marker := bytes[pos]
				pos++
				if marker == 1 || (marker >= 0xd0 && marker <= 0xd7) {
					continue
				}
				if marker == 0 || marker == 0xd8 || marker == 0xd9 || marker == 0xda || pos+2 > end {
					break
				}
				length := int(binary.BigEndian.Uint16(bytes[pos : pos+2]))
				if length < 2 || length > end-pos {
					break
				}
				if marker >= 0xc0 && marker <= 0xc3 {
					if length < 8 {
						break
					}
					height = int(binary.BigEndian.Uint16(bytes[pos+3 : pos+5]))
					width = int(binary.BigEndian.Uint16(bytes[pos+5 : pos+7]))
					break
				}
				pos += length
			}
		}
		if width <= 0 || width > 4096 || height <= 0 || height > 4096 {
			return fail()
		}
		totalPixels += int64(width) * int64(height)
		if totalPixels > 16_777_216 {
			return fail()
		}
	}

	if len(model.Scenes) < 1 || len(model.Scenes) > 16 {
		return fail()
	}
	for _, scene := range model.Scenes {
		seen := make(map[int]bool)
		var visit func(idx, depth int) bool
		visit = func(idx, depth int) bool {
			if idx < 0 || idx >= len(model.Nodes) || seen[idx] || depth >= 128 {
				return false
			}
			seen[idx] = true
			for _, child := range model.Nodes[idx].Children {
				if !visit(child, depth+1) {
					return false
				}
			}
			return true
		}
		for _, root := range scene.Nodes {
			if !visit(root, 0) {
				return fail()
			}
		}
	}

	return nil
}
