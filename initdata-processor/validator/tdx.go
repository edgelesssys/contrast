// Copyright 2025 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package validator

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// tdxDigestGetter obtains the expected initdata digest from MRCONFIGID.
//
// On TDX, the guest TD obtains a report directly from the TDX module using a TDCALL. This TDCALL
// can't be observed by the hypervisor because request and response are exchanged on encrypted TD
// memory. Documentation for this is somewhat scattered, but a good starting point may be the TDX
// module spec [1], section 24.3.3. It's important to use the low-level interface here, because the
// APIs of go-tdx-guest obtain the quote from the QGS over host-controlled memory.
//
// [1]: https://cdrdv2-public.intel.com/733568/tdx-module-1.0-public-spec-344425005.pdf
type tdxDigestGetter struct{}

func (g *tdxDigestGetter) GetDigest() ([]byte, error) {
	f, err := os.OpenFile(devTDXGuest, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("opening %q for reading: %w", devTDXGuest, err)
	}
	defer f.Close()

	req := tdxReportReq{ReportData: [64]byte{}}
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), tdxCommandGetReport0, uintptr(unsafe.Pointer(&req)))
	if errno != 0 {
		return nil, fmt.Errorf("requesting TDX report via ioctl: %w", errno)
	}
	return req.TDReport[mrConfigIDStart:mrConfigIDEnd], nil
}

const (
	devTDXGuest = "/dev/tdx_guest"

	// 22.6.2. TDREPORT_STRUCT:
	//   - 512 byte offset to TDInfo
	//   - 64 byte offset to MRCONFIGID
	//   - MRCONFIGID is 48 bytes long

	tdInfoOffset    = 512
	mrConfigIDStart = tdInfoOffset + 64
	mrConfigIDEnd   = mrConfigIDStart + 48

	iocWrite = 1
	iocRead  = 2

	iocCommandShift = 0
	iocTypeShift    = 8
	iocSizeShift    = 16
	iocDirShift     = 30

	iocReportDataSize = 64
	iocReportSize     = 1024
	iocCommand        = 1
	iocType           = 'T'

	// tdxCommandGetReport0 is the ioctl request number for the TDG.MR.REPORT TDCALL.
	//
	// https://github.com/torvalds/linux/blob/72b3a0e/include/uapi/linux/tdx-guest.h#L33-L40
	tdxCommandGetReport0 = (iocRead|iocWrite)<<iocDirShift |
		(iocReportDataSize+iocReportSize)<<iocSizeShift |
		iocType<<iocTypeShift |
		iocCommand<<iocCommandShift
)

// tdxReportReq is the argument for the TDG.MR.REPORT TDCALL.
//
// https://github.com/torvalds/linux/blob/72b3a0e6557f818be7b3c23b27c6e65cb9b501c4/include/uapi/linux/tdx-guest.h#L20-L31
type tdxReportReq struct {
	ReportData [iocReportDataSize]byte
	TDReport   [iocReportSize]byte
}
