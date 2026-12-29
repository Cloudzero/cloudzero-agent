// SPDX-FileCopyrightText: Copyright (c) 2016-2026, CloudZero, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package domain_test

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	config "github.com/cloudzero/cloudzero-agent/app/config/gator"
	"github.com/cloudzero/cloudzero-agent/app/domain"
	"github.com/cloudzero/cloudzero-agent/app/domain/testdata"
	"github.com/cloudzero/cloudzero-agent/app/types/mocks"
)

func TestPutMetrics(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	initialTime := time.Date(2023, 10, 1, 12, 0, 0, 0, time.UTC)
	mockClock := mocks.NewMockClock(initialTime)

	ctx := context.Background()
	cfg := config.Settings{
		CloudAccountID: "123456789012",
		Region:         "us-west-2",
		ClusterName:    "testcluster",
		Cloudzero: config.Cloudzero{
			Host:           "api.cloudzero.com",
			RotateInterval: 10 * time.Second,
		},
	}

	t.Run("V1 Decode with Compression", func(t *testing.T) {
		storage := mocks.NewMockStore(ctrl)
		storage.EXPECT().Put(ctx, gomock.Any()).Return(nil)
		storage.EXPECT().Flush().Return(nil)
		d, err := domain.NewMetricCollector(&cfg, mockClock, storage, nil)
		require.NoError(t, err)
		defer d.Close()

		payload, _, _, err := testdata.BuildWriteRequest(testdata.WriteRequestFixture.Timeseries, nil, nil, nil, nil, "snappy")
		require.NoError(t, err)
		stats, err := d.PutMetrics(ctx, "application/x-protobuf", "snappy", payload)
		assert.NoError(t, err)
		assert.Nil(t, stats)
	})

	t.Run("V2 Decode Path", func(t *testing.T) {
		storage := mocks.NewMockStore(ctrl)
		storage.EXPECT().Put(ctx, gomock.Any()).Return(nil)
		storage.EXPECT().Flush().Return(nil)
		d, err := domain.NewMetricCollector(&cfg, mockClock, storage, nil)
		require.NoError(t, err)
		defer d.Close()

		payload, _, _, err := testdata.BuildV2WriteRequest(
			testdata.WriteV2RequestFixture.Timeseries,
			testdata.WriteV2RequestFixture.Symbols,
			nil,
			nil,
			nil,
			"snappy",
		)
		assert.NoError(t, err)

		stats, err := d.PutMetrics(ctx, "application/x-protobuf;proto=io.prometheus.write.v2.Request", "snappy", payload)
		assert.NoError(t, err)
		assert.NotNil(t, stats)
	})
}

// snappyHeader returns a snappy block that holds only the length header,
// declaring n decompressed bytes.
func snappyHeader(n uint64) []byte {
	return binary.AppendUvarint(nil, n)
}

func TestDecodeSnappy(t *testing.T) {
	tests := []struct {
		name    string
		src     []byte
		want    []byte
		wantErr error
		anyErr  bool
	}{
		{
			name: "decodes a valid block",
			src:  []byte{0x05, 0x10, 'h', 'e', 'l', 'l', 'o'},
			want: []byte("hello"),
		},
		{
			name:    "rejects a header declaring 4 GiB",
			src:     snappyHeader(0xFFFFFFFF),
			wantErr: domain.ErrPayloadTooLarge,
		},
		{
			name:    "rejects a header one byte over the limit",
			src:     snappyHeader(domain.MaxDecodedPayloadSize + 1),
			wantErr: domain.ErrPayloadTooLarge,
		},
		{
			name:   "passes a header at the limit on to the decoder",
			src:    snappyHeader(domain.MaxDecodedPayloadSize),
			anyErr: true, // the block has no data, so the decoder reports corrupt input
		},
		{
			name:   "rejects an empty block",
			src:    []byte{},
			anyErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := domain.DecodeSnappy(tt.src)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			if tt.anyErr {
				require.Error(t, err)
				assert.NotErrorIs(t, err, domain.ErrPayloadTooLarge)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestDecodeSnappy_OversizedHeaderDoesNotAllocate verifies that a header declaring
// a huge decompressed size is rejected before the decoder allocates that size.
func TestDecodeSnappy_OversizedHeaderDoesNotAllocate(t *testing.T) {
	src := snappyHeader(0xFFFFFFFF)

	allocs := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _ = domain.DecodeSnappy(src)
		}
	})

	assert.Less(t, allocs.AllocedBytesPerOp(), int64(4096))
}

func TestPutMetrics_RejectsOversizedDecodedPayload(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	cfg := config.Settings{
		CloudAccountID: "123456789012",
		Region:         "us-west-2",
		ClusterName:    "testcluster",
		Cloudzero: config.Cloudzero{
			Host:           "api.cloudzero.com",
			RotateInterval: 10 * time.Second,
		},
	}

	// No expectations on the store. The payload must be rejected before storage.
	storage := mocks.NewMockStore(ctrl)
	storage.EXPECT().Flush().Return(nil).AnyTimes()
	d, err := domain.NewMetricCollector(&cfg, mocks.NewMockClock(time.Date(2023, 10, 1, 12, 0, 0, 0, time.UTC)), storage, nil)
	require.NoError(t, err)
	defer d.Close()

	_, err = d.PutMetrics(context.Background(), "application/x-protobuf", "snappy", snappyHeader(0xFFFFFFFF))
	require.ErrorIs(t, err, domain.ErrPayloadTooLarge)
}

const v2ContentType = "application/x-protobuf;proto=io.prometheus.write.v2.Request"

// TestPutMetrics_ClientErrors verifies that every failure caused by the request
// itself is reported as ErrInvalidRequest, and that nothing reaches the store.
func TestPutMetrics_ClientErrors(t *testing.T) {
	validV1, _, _, err := testdata.BuildWriteRequest(testdata.WriteRequestFixture.Timeseries, nil, nil, nil, nil, "snappy")
	require.NoError(t, err)
	oddLabelsRefs, err := testdata.BuildRawV2Payload(testdata.OddLabelsRefsV2Request)
	require.NoError(t, err)
	badProto := snappy.Encode(nil, []byte{0xff, 0xff, 0xff})

	tests := []struct {
		name        string
		contentType string
		body        []byte
	}{
		{name: "unsupported content type", contentType: "text/plain", body: validV1},
		{name: "unknown proto message", contentType: "application/x-protobuf;proto=bogus", body: validV1},
		{name: "corrupt snappy", contentType: "application/x-protobuf", body: []byte{0x0a, 0x01}},
		{name: "malformed v1 protobuf", contentType: "application/x-protobuf", body: badProto},
		{name: "malformed v2 protobuf", contentType: v2ContentType, body: badProto},
		{name: "odd number of v2 label references", contentType: v2ContentType, body: oddLabelsRefs},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			// No Put expectation. The request must be rejected before storage.
			storage := mocks.NewMockStore(ctrl)
			storage.EXPECT().Flush().Return(nil).AnyTimes()
			d, err := domain.NewMetricCollector(&config.Settings{}, mocks.NewMockClock(time.Date(2023, 10, 1, 12, 0, 0, 0, time.UTC)), storage, nil)
			require.NoError(t, err)
			defer d.Close()

			require.NotPanics(t, func() {
				_, err = d.PutMetrics(context.Background(), tt.contentType, "snappy", tt.body)
			})
			require.ErrorIs(t, err, domain.ErrInvalidRequest)
		})
	}
}

// TestPutMetrics_StoreErrorIsNotClientError verifies that a storage failure is
// not reported as ErrInvalidRequest, so callers still treat it as a server error.
func TestPutMetrics_StoreErrorIsNotClientError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	storage := mocks.NewMockStore(ctrl)
	storage.EXPECT().Put(gomock.Any(), gomock.Any()).Return(errors.New("boom"))
	storage.EXPECT().Flush().Return(nil).AnyTimes()
	d, err := domain.NewMetricCollector(&config.Settings{}, mocks.NewMockClock(time.Date(2023, 10, 1, 12, 0, 0, 0, time.UTC)), storage, nil)
	require.NoError(t, err)
	defer d.Close()

	payload, _, _, err := testdata.BuildWriteRequest(testdata.WriteRequestFixture.Timeseries, nil, nil, nil, nil, "snappy")
	require.NoError(t, err)

	_, err = d.PutMetrics(context.Background(), "application/x-protobuf", "snappy", payload)
	require.Error(t, err)
	assert.NotErrorIs(t, err, domain.ErrInvalidRequest)
}
