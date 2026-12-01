package needle

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
)

const (
	Magic       uint32 = 0x48595354 // ASCII "HYST"
	FlagActive  byte   = 0
	FlagDeleted byte   = 1
	SizeFull    byte   = 0
	SizeThumb   byte   = 1
	HeaderSize         = 11
	FooterSize         = 4
)

var (
	ErrInvalidMagic   = errors.New("invalid needle magic bytes")
	ErrCorruptNeedle  = errors.New("needle checksum mismatch or truncated")
	ErrInvalidSize    = errors.New("size must be 'full' or 'thumb'")
	ErrInvalidPhotoID = errors.New("photo_id must be 1..255 bytes")
)

func SizeToByte(size string) (byte, error) {
	switch size {
	case "full":
		return SizeFull, nil
	case "thumb":
		return SizeThumb, nil
	default:
		return 0, ErrInvalidSize
	}
}

func ByteToSize (b byte) string {
	if b == SizeThumb{
		return "thumb"
	}else {
		return "full"
	}
}

//Encode photo into continous bytes
func Encode(photoID string, sizeByte byte, flags byte, data []byte) ([]byte, error) {
	if len(photoID) == 0 || len(photoID) > 255 {
		return nil, ErrInvalidPhotoID
	}

	idLen := len(photoID)
	dataLen := len(data)
	totalLen := HeaderSize + idLen + dataLen + FooterSize

	buf := make([]byte, totalLen)
	binary.BigEndian.PutUint32(buf[0:4], Magic)
	buf[4] = flags
	buf[5] = byte(idLen)
	buf[6] = sizeByte
	binary.BigEndian.PutUint32(buf[7:11], uint32(dataLen))

	copy(buf[11:11+idLen], photoID)
	copy(buf[11+idLen:11+idLen+dataLen], data)

	checksum := crc32.ChecksumIEEE(buf[:totalLen-FooterSize])
	binary.BigEndian.PutUint32(buf[totalLen-FooterSize:], checksum)
	return buf, nil
}

//parses the fixed 11 byte header to know the full needle length for the volume scanner
func DecodeHeader(hdr []byte) (flags byte, idLen int, sizeByte byte, dataLen uint32, err error) {
	if len(hdr) < HeaderSize {
		return 0, 0, 0, 0, ErrCorruptNeedle
	}
	if binary.BigEndian.Uint32(hdr[0:4]) != Magic {
		return 0, 0, 0, 0, ErrInvalidMagic
	}
	flags = hdr[4]
	idLen = int(hdr[5])
	sizeByte = hdr[6]
	dataLen = binary.BigEndian.Uint32(hdr[7:11])
	if idLen == 0 {
		return 0, 0, 0, 0, ErrInvalidPhotoID
	}
	return flags, idLen, sizeByte, dataLen, nil
}

func VerifyAndExtract(raw []byte) (photoID string, sizeByte byte, flags byte, data []byte, err error) {
	if len(raw) < HeaderSize+FooterSize {
		return "", 0, 0, nil, ErrCorruptNeedle
	}
	flags, idLen, sizeByte, dataLen, err := DecodeHeader(raw[:HeaderSize])
	if err != nil {
		return "", 0, 0, nil, err
	}

	expectedTotal := HeaderSize + idLen + int(dataLen) + FooterSize
	if len(raw) != expectedTotal {
		return "", 0, 0, nil, fmt.Errorf("%w: got %d bytes, expected %d", ErrCorruptNeedle, len(raw), expectedTotal)
	}

	expectedCRC := binary.BigEndian.Uint32(raw[expectedTotal-FooterSize:])
	actualCRC := crc32.ChecksumIEEE(raw[:expectedTotal-FooterSize])
	if expectedCRC != actualCRC {
		return "", 0, 0, nil, ErrCorruptNeedle
	}

	photoID = string(raw[HeaderSize : HeaderSize+idLen])
	payload := make([]byte, dataLen)
	copy(payload, raw[HeaderSize+idLen:expectedTotal-FooterSize])
	return photoID, sizeByte, flags, payload, nil
}