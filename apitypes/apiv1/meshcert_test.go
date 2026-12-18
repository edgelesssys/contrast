// Copyright 2026 Edgeless Systems GmbH
// SPDX-License-Identifier: BUSL-1.1

package apiv1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMeshCertChallenge(t *testing.T) {
	nonce := make([]byte, NonceSize)
	for i := range nonce {
		nonce[i] = byte(i)
	}

	header := MeshCertChallenge(nonce)
	assert.Equal(t, `contrast-attestation-v1 nonce="AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="`, header)

	got, err := ParseMeshCertChallenge(header)
	require.NoError(t, err)
	assert.Equal(t, nonce, got)
}

func TestParseMeshCertChallengeRejectsBadInput(t *testing.T) {
	for name, header := range map[string]string{
		"empty":            "",
		"other scheme":     `Bearer nonce="AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="`,
		"no nonce":         "contrast-attestation-v1",
		"unquoted":         "contrast-attestation-v1 nonce=AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=",
		"not base64":       `contrast-attestation-v1 nonce="!!!"`,
		"short nonce":      `contrast-attestation-v1 nonce="AAEC"`,
		"unterminated":     `contrast-attestation-v1 nonce="AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=`,
		"different params": `contrast-attestation-v1 foo="AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseMeshCertChallenge(header)
			assert.Error(t, err)
		})
	}
}
