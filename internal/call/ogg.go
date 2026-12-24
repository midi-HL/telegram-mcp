package call

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

// Ogg Opus 读写（最小实现）：出向把 ffmpeg 产出的 Ogg Opus 拆成 Opus 包喂 RTP；
// 入向把 RTP 里的 Opus 包重新封装成 Ogg Opus 送 ASR。

var oggCRCTable [256]uint32

func init() {
	for i := 0; i < 256; i++ {
		r := uint32(i) << 24
		for j := 0; j < 8; j++ {
			if r&0x80000000 != 0 {
				r = (r << 1) ^ 0x04c11db7
			} else {
				r <<= 1
			}
		}
		oggCRCTable[i] = r
	}
}

func oggCRC(data []byte) uint32 {
	var crc uint32
	for _, b := range data {
		crc = (crc << 8) ^ oggCRCTable[byte(crc>>24)^b]
	}
	return crc
}

// parseOggOpusPackets 从 Ogg Opus 字节流提取音频包（跳过 OpusHead/OpusTags）。
func parseOggOpusPackets(data []byte) ([][]byte, error) {
	var packets [][]byte
	var cur []byte
	for len(data) > 0 {
		if len(data) < 27 || string(data[:4]) != "OggS" || data[4] != 0 || (data[5]&1 != 0) != (len(cur) != 0) {
			return nil, fmt.Errorf("无效的 Ogg 页头")
		}
		nSeg := int(data[26])
		if len(data) < 27+nSeg {
			return nil, io.ErrUnexpectedEOF
		}
		segs := data[27 : 27+nSeg]
		body := data[27+nSeg:]
		off := 0
		for _, s := range segs {
			if off+int(s) > len(body) {
				return nil, io.ErrUnexpectedEOF
			}
			cur = append(cur, body[off:off+int(s)]...)
			off += int(s)
			if s < 255 {
				packets = append(packets, cur)
				cur = nil
			}
		}
		data = body[off:]
	}
	if len(cur) != 0 {
		return nil, io.ErrUnexpectedEOF
	}
	if len(packets) < 3 || len(packets[0]) < 19 || !bytes.HasPrefix(packets[0], []byte("OpusHead")) || !bytes.HasPrefix(packets[1], []byte("OpusTags")) {
		return nil, fmt.Errorf("缺少 Ogg Opus 头或音频包")
	}
	for _, packet := range packets[2:] {
		if len(packet) == 0 {
			return nil, fmt.Errorf("空 Opus 音频包")
		}
	}
	return packets[2:], nil
}

// buildOggOpus 把 Opus 包（假定 20ms/包、48kHz）封装为 Ogg Opus。
func buildOggOpus(packets [][]byte) []byte {
	var buf bytes.Buffer
	serial := uint32(0x74676d63) // "tgmc"
	seq := uint32(0)
	writePage := func(headerType byte, granule uint64, payload []byte) {
		// 分段表
		var segs []byte
		n := len(payload)
		for n >= 255 {
			segs = append(segs, 255)
			n -= 255
		}
		segs = append(segs, byte(n))
		page := &bytes.Buffer{}
		page.WriteString("OggS")
		page.WriteByte(0)
		page.WriteByte(headerType)
		_ = binary.Write(page, binary.LittleEndian, granule)
		_ = binary.Write(page, binary.LittleEndian, serial)
		_ = binary.Write(page, binary.LittleEndian, seq)
		seq++
		page.Write([]byte{0, 0, 0, 0}) // CRC 占位
		page.WriteByte(byte(len(segs)))
		page.Write(segs)
		page.Write(payload)
		b := page.Bytes()
		crc := oggCRC(b)
		binary.LittleEndian.PutUint32(b[22:26], crc)
		buf.Write(b)
	}
	head := []byte("OpusHead")
	head = append(head, 1, 1, 0, 0, 0x80, 0xbb, 0x00, 0x00, 0x00, 0x00, 0)
	writePage(0x02, 0, head)
	tags := []byte("OpusTags")
	const vendor = "tgmcp"
	tags = binary.LittleEndian.AppendUint32(tags, uint32(len(vendor)))
	tags = append(tags, vendor...)
	tags = append(tags, 0, 0, 0, 0)
	writePage(0x00, 0, tags)
	granule := uint64(0)
	for i, p := range packets {
		granule += 960 // 20ms @48k
		ht := byte(0)
		if i == len(packets)-1 {
			ht = 0x04
		}
		writePage(ht, granule, p)
	}
	return buf.Bytes()
}
