/*
 Copyright © 2026 Dell Inc. or its subsidiaries. All Rights Reserved.

 Licensed under the Apache License, Version 2.0 (the "License");
 you may not use this file except in compliance with the License.
 You may obtain a copy of the License at
      http://www.apache.org/licenses/LICENSE-2.0
 Unless required by applicable law or agreed to in writing, software
 distributed under the License is distributed on an "AS IS" BASIS,
 WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 See the License for the specific language governing permissions and
 limitations under the License.
*/

package pmax

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	types "github.com/dell/gopowermax/v2/types/v100"
	"github.com/stretchr/testify/assert"
)

const partialSnapshotCopyBody = `{
	"http_status_code": 206,
	"summary": {"total": 1, "partially_succeeded": 1, "succeeded": 0, "failed": 0, "not_run": 0, "rejected": 0},
	"results": {"result": [{
		"volume": {"id": "001A4", "identifier": "csi-CSM-csivol-7aa9c896c8-virt-clone-clones"},
		"status": "partialSuccess",
		"messages": {"message": [{"code": "0x020e0102", "severity": "Error", "message": "Error creating bulk volumes from snapshot : Unable to acquire the Symmetrix device lock"}]},
		"steps": [
			{"status": "success", "description": "Create [1] volume, add volume to storage group, and set identifier"},
			{"status": "failed", "description": "Copy Data from snapshot [111775356673](00143)"}
		]
	}]}
}`

func TestCreateVolumePartialSuccessErrorKeepsDetails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte(partialSnapshotCopyBody))
	}))
	defer server.Close()

	c, err := NewClientWithArgs(server.URL, "", true, true, "")
	assert.NoError(t, err)
	c.SetAllowedArrays([]string{"testSymID"})

	resp, err := c.CreateVolume(context.Background(), "testSymID", types.CreateVolumesRequest{
		Volumes: []types.VolumeRequestParam{{Volume: &types.ExistingVolumeRequestParam{Identifier: "vol"}}},
	})

	assert.Error(t, err)
	assert.ErrorContains(t, err, "none succeeded (total=1, partially_succeeded=1, not_run=0)")
	assert.ErrorContains(t, err, "status partialSuccess")
	assert.ErrorContains(t, err, "0x020e0102: Error creating bulk volumes from snapshot : Unable to acquire the Symmetrix device lock")
	assert.ErrorContains(t, err, `step "Copy Data from snapshot [111775356673](00143)" failed`)
	assert.NotContains(t, err.Error(), "Create [1] volume", "successful steps are not part of the failure")
	if assert.NotNil(t, resp, "the response is returned with the error so callers can clean up") {
		assert.Equal(t, "001A4", resp.Results.Result[0].Volume.ID)
	}
}

func TestCreateVolumesNoneSucceededMessage(t *testing.T) {
	tests := []struct {
		name string
		resp *types.CreateVolumesResponse
		want string
	}{
		{
			name: "counts only",
			resp: &types.CreateVolumesResponse{Summary: types.ResponseSummary{Total: 2, NotRun: 2}},
			want: "create volumes failed: none succeeded (total=2, partially_succeeded=0, not_run=2)",
		},
		{
			name: "message without a code",
			resp: &types.CreateVolumesResponse{
				Summary: types.ResponseSummary{Total: 1},
				Results: types.CreateVolumesResults{Result: []types.CreateVolumeResponseItem{{
					Messages: &types.ResponseMessages{Message: []types.ResponseMessage{{Message: "no code"}}},
				}}},
			},
			want: "create volumes failed: none succeeded (total=1, partially_succeeded=0, not_run=0): no code",
		},
		{
			name: "only non-successful steps are listed",
			resp: &types.CreateVolumesResponse{
				Summary: types.ResponseSummary{Total: 1, PartiallySucceeded: 1},
				Results: types.CreateVolumesResults{Result: []types.CreateVolumeResponseItem{{
					Steps: []types.ResponseStep{
						{Status: "success", Description: "created"},
						{Status: "failed", Description: "copied"},
					},
				}}},
			},
			want: `create volumes failed: none succeeded (total=1, partially_succeeded=1, not_run=0): step "copied" failed`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, createVolumesNoneSucceededMessage(tc.resp))
		})
	}
}

func TestCreateVolumesNoneSucceededMessageVolumeAndStepDetails(t *testing.T) {
	tests := []struct {
		name string
		resp *types.CreateVolumesResponse
		want string
	}{
		{
			name: "each result is attributed to its volume identifier",
			resp: &types.CreateVolumesResponse{
				Summary: types.ResponseSummary{Total: 2, PartiallySucceeded: 2},
				Results: types.CreateVolumesResults{Result: []types.CreateVolumeResponseItem{
					{Volume: &types.VolumeRefResponse{ID: "001A4", Identifier: "vol-a"}, Status: "partialSuccess"},
					{Volume: &types.VolumeRefResponse{ID: "001A5", Identifier: "vol-b"}, Status: "partialSuccess",
						Messages: &types.ResponseMessages{Message: []types.ResponseMessage{{Code: "0x1", Message: "boom"}}}},
				}},
			},
			want: "create volumes failed: none succeeded (total=2, partially_succeeded=2, not_run=0): " +
				"volume vol-a: status partialSuccess; volume vol-b: status partialSuccess; 0x1: boom",
		},
		{
			name: "volume ID is used when there is no identifier",
			resp: &types.CreateVolumesResponse{
				Summary: types.ResponseSummary{Total: 1},
				Results: types.CreateVolumesResults{Result: []types.CreateVolumeResponseItem{
					{Volume: &types.VolumeRefResponse{ID: "001A4"}, Status: "failed"},
				}},
			},
			want: "create volumes failed: none succeeded (total=1, partially_succeeded=0, not_run=0): volume 001A4: status failed",
		},
		{
			name: "a volume without details adds nothing",
			resp: &types.CreateVolumesResponse{
				Summary: types.ResponseSummary{Total: 1},
				Results: types.CreateVolumesResults{Result: []types.CreateVolumeResponseItem{
					{Volume: &types.VolumeRefResponse{ID: "001A4"}},
				}},
			},
			want: "create volumes failed: none succeeded (total=1, partially_succeeded=0, not_run=0)",
		},
		{
			name: "a step without a status is reported as unknown",
			resp: &types.CreateVolumesResponse{
				Summary: types.ResponseSummary{Total: 1},
				Results: types.CreateVolumesResults{Result: []types.CreateVolumeResponseItem{{
					Steps: []types.ResponseStep{{Description: "copied"}},
				}}},
			},
			want: `create volumes failed: none succeeded (total=1, partially_succeeded=0, not_run=0): step "copied" status unknown`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, createVolumesNoneSucceededMessage(tc.resp))
		})
	}
}
