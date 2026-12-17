// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

// package qgs provides data structures for interacting with the Intel Quote Generation Service.
//
// There is no publicly documented API, this library is written based on the C++ implementation in
// Intel DCAP.
//
// https://github.com/intel/confidential-computing.tee.dcap/tree/a6c3631/QuoteGeneration/quote_wrapper/qgs_msg_lib
package qgs

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"

	"github.com/edgelesssys/go-tdx-guest/verify"
)

type messageType = uint32

const (
	messageTypeGetCollateralRequest  messageType = 2
	messageTypeGetCollateralResponse messageType = 3
)

type header struct {
	majorVersion uint16
	minorVersion uint16
	messageType  messageType
	size         uint32
	responseCode uint32
}

const (
	lenHeader = 16
	lenFSMPC  = 6
)

func (h *header) marshalBinary() []byte {
	buf := make([]byte, 0, lenHeader)
	buf = binary.LittleEndian.AppendUint16(buf, h.majorVersion)
	buf = binary.LittleEndian.AppendUint16(buf, h.minorVersion)
	buf = binary.LittleEndian.AppendUint32(buf, h.messageType)
	buf = binary.LittleEndian.AppendUint32(buf, h.size)
	buf = binary.LittleEndian.AppendUint32(buf, h.responseCode)
	return buf
}

func (h *header) unmarshalBinary(data []byte) error {
	if len(data) != lenHeader {
		return fmt.Errorf("wrong header size: expected %d, got %d", lenHeader, len(data))
	}
	h.majorVersion = binary.LittleEndian.Uint16(data[0:2])
	h.minorVersion = binary.LittleEndian.Uint16(data[2:4])
	h.messageType = binary.LittleEndian.Uint32(data[4:8])
	h.size = binary.LittleEndian.Uint32(data[8:12])
	h.responseCode = binary.LittleEndian.Uint32(data[12:16])
	return nil
}

// CAType represents the CA types for which collateral can be fetched.
type CAType string

// Valid CAType values.
const (
	CATypePlatform  CAType = "platform"
	CATypeProcessor CAType = "processor"
)

// GetCollateralRequest asks the server for collateral for the given FMSPC and CAType.
type GetCollateralRequest struct {
	FMSPC  [lenFSMPC]byte
	CAType CAType
}

func (r *GetCollateralRequest) marshalBinary() []byte {
	// CAType is a serialized C-string with trailing 0 byte.
	lenCAType := len(r.CAType) + 1
	size := uint32( /*sizes*/ 8 + lenFSMPC + lenCAType)
	buf := make([]byte, 0, size)

	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(r.FMSPC)))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(lenCAType))
	buf = append(buf, r.FMSPC[:]...)
	buf = append(buf, r.CAType...)
	buf = append(buf, 0)
	return buf
}

// GetCollateralResponse is the QGS response to GetCollateralRequest.
type GetCollateralResponse struct {
	MajorVersion uint16
	MinorVersion uint16

	PCKCRLIssuerChain     []byte
	RootCACRL             []byte
	PCKCRL                []byte
	TCBInfoIssuerChain    []byte
	TCBInfo               []byte
	QEIdentityIssuerChain []byte
	QEIdentity            []byte
}

func (r *GetCollateralResponse) unmarshalBinary(data []byte) error {
	// The response is structured like this:
	//   - Major and Minor version, 2 byte each
	//   - the sizes of all seven field items, 4 byte each
	//   - the field items themselves, variable size
	//
	// In order to simplify the deserialization, we'll treat the field items as array entries we
	// can loop over.
	receivers := []*[]byte{
		&r.PCKCRLIssuerChain,
		&r.RootCACRL,
		&r.PCKCRL,
		&r.TCBInfoIssuerChain,
		&r.TCBInfo,
		&r.QEIdentityIssuerChain,
		&r.QEIdentity,
	}

	// Even if all data fields are empty, we need to have at least the following number of bytes.
	fixedDataLen := /*versions*/ 4 + /*blob lengths*/ 4*len(receivers)
	if len(data) < fixedDataLen {
		return fmt.Errorf("body too short: expected at least %d more bytes, got %d", fixedDataLen, len(data))
	}

	// Two version numbers
	r.MajorVersion = binary.LittleEndian.Uint16(data[0:2])
	r.MinorVersion = binary.LittleEndian.Uint16(data[2:4])

	// We're iterating over both the size headers and the field items simultaneously.
	// i tracks the current field item number, offset tracks the field item positions in the data
	// section.
	offset := uint32(fixedDataLen)
	for i, recv := range receivers {
		size := binary.LittleEndian.Uint32(data[(i+1)*4 : (i+2)*4])
		if size > uint32(len(data))-offset {
			return fmt.Errorf("field %d: size %d exceeds remaining %d bytes", i, size, uint32(len(data))-offset)
		}
		*recv = data[offset : offset+size]
		offset += size
	}
	if offset != uint32(len(data)) {
		return fmt.Errorf("found %d trailing bytes", len(data)-int(offset))
	}

	// The following items are serialized C-strings and contain a trailing 0x00 byte.
	// We remove it to facilitate further processing in Go (PEM, JSON and Hex encodings).
	null := []byte{0}
	r.PCKCRLIssuerChain = bytes.TrimSuffix(r.PCKCRLIssuerChain, null)
	r.TCBInfoIssuerChain = bytes.TrimSuffix(r.TCBInfoIssuerChain, null)
	r.QEIdentityIssuerChain = bytes.TrimSuffix(r.QEIdentityIssuerChain, null)
	r.TCBInfo = bytes.TrimSuffix(r.TCBInfo, null)
	r.QEIdentity = bytes.TrimSuffix(r.QEIdentity, null)
	r.PCKCRL = bytes.TrimSuffix(r.PCKCRL, null)
	r.RootCACRL = bytes.TrimSuffix(r.RootCACRL, null)

	return nil
}

// ToTDXGuest converts the QGS collateral response to the RawCollateral structure used by go-tdx-guest.
//
// QGS serves the collateral in the same formats as the Intel PCS, except for the CRLs, which are
// hex-encoded. The issuer chains are in the same order, signing certificate followed by root.
// The collateral is not trusted, go-tdx-guest parses and verifies it.
func (r *GetCollateralResponse) ToTDXGuest() (*verify.RawCollateral, error) {
	pckCRL, err := hexDecode(r.PCKCRL)
	if err != nil {
		return nil, fmt.Errorf("decoding PCK CRL: %w", err)
	}
	rootCRL, err := hexDecode(r.RootCACRL)
	if err != nil {
		return nil, fmt.Errorf("decoding root CA CRL: %w", err)
	}
	return &verify.RawCollateral{
		TcbInfo:               r.TCBInfo,
		TcbInfoIssuerChain:    r.TCBInfoIssuerChain,
		QeIdentity:            r.QEIdentity,
		QeIdentityIssuerChain: r.QEIdentityIssuerChain,
		PckCrl:                pckCRL,
		PckCrlIssuerChain:     r.PCKCRLIssuerChain,
		RootCaCrl:             rootCRL,
	}, nil
}

func hexDecode(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	return hex.DecodeString(string(data))
}
