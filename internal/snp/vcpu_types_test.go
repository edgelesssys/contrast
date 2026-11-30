// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package snp

import (
	"strings"
	"testing"

	"github.com/edgelesssys/go-sev-guest/abi"
	"github.com/edgelesssys/go-sev-guest/proto/sevsnp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCPUSigForProduct(t *testing.T) {
	testCases := map[string]struct {
		product string
		want    uint32
		wantErr bool
	}{
		"Milan":   {product: "Milan", want: 0x00a00f11},
		"Genoa":   {product: "Genoa", want: 0x00a10f10},
		"Turin":   {product: "Turin", want: 0x00b00f00},
		"unknown": {product: "Rome", wantErr: true},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			got, err := CPUSigForProduct(tc.product)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			// The signature must map back to the product line that go-sev-guest derives from it.
			assert.Equal(t, sevsnp.SevProduct_SevProductName(sevsnp.SevProduct_SevProductName_value["SEV_PRODUCT_"+strings.ToUpper(tc.product)]), abi.SevProductFromCpuid1Eax(got).GetName())
		})
	}
}
