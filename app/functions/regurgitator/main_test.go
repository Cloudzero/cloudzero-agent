// SPDX-FileCopyrightText: Copyright (c) 2016-2026, CloudZero, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/golang/snappy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/cloudzero/cloudzero-agent/app/domain"
)

func TestReadRemoteWriteBody(t *testing.T) {
	tests := []struct {
		name    string
		body    io.Reader
		want    []byte
		wantErr error
		anyErr  bool
	}{
		{
			name: "decodes a valid body",
			body: bytes.NewReader(snappy.Encode(nil, []byte("hello"))),
			want: []byte("hello"),
		},
		{
			name:    "rejects a header declaring 4 GiB",
			body:    bytes.NewReader(binary.AppendUvarint(nil, 0xFFFFFFFF)),
			wantErr: domain.ErrPayloadTooLarge,
		},
		{
			name:   "rejects a body over the read limit",
			body:   bytes.NewReader(make([]byte, domain.MaxDecodedPayloadSize+1)),
			anyErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/", tt.body)

			got, err := readRemoteWriteBody(w, r)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			if tt.anyErr {
				var maxErr *http.MaxBytesError
				require.ErrorAs(t, err, &maxErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
