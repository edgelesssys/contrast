package pci

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

func TestVerifyPCICount(t *testing.T) {
	devices := fstest.MapFS{"0000:00:00.0/class": {Data: []byte("0x060000\n")}}
	require.NoError(t, VerifyPCICount(devices, 0))
	require.Error(t, VerifyPCICount(devices, 1))

	devices["0000:01:00.0/class"] = &fstest.MapFile{Data: []byte("0x030200\n")}
	devices["0000:02:00.0/class"] = &fstest.MapFile{Data: []byte("0x120000\n")}
	require.Error(t, VerifyPCICount(devices, 0))
	require.Error(t, VerifyPCICount(devices, 1))
	require.NoError(t, VerifyPCICount(devices, 2))

	require.Error(t, VerifyPCICount(fstest.MapFS{}, 0))
	require.Error(t, VerifyPCICount(fstest.MapFS{"0000:00:00.0/vendor": {}}, 0))
	require.Error(t, VerifyPCICount(fstest.MapFS{"0000:00:00.0/class": {Data: []byte("unknown")}}, 0))
}
