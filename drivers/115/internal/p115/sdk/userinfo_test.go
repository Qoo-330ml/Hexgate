package sdk

import (
	"encoding/json"
	"testing"
)

func TestUserInfoRespUnmarshalNonVipArrayPrivilege(t *testing.T) {
	raw := `{
		"state": true,
		"code": 0,
		"message": "",
		"data": {
			"device": 1,
			"rank": 0,
			"liang": 0,
			"mark": 0,
			"mark1": 0,
			"vip": 0,
			"expire": 0,
			"global": 0,
			"forever": 0,
			"is_privilege": false,
			"privilege": [],
			"user_name": "Qoo小号",
			"face": "https://img.115.com/face.jpg",
			"user_id": 12345678
		}
	}`

	var resp UserInfoResp
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal non-vip UserInfoResp failed: %v", err)
	}
	if !resp.State {
		t.Fatalf("expected state=true")
	}
	if resp.UserInfo.UserName != "Qoo小号" || resp.UserInfo.UserID != 12345678 {
		t.Fatalf("unexpected user info: %+v", resp.UserInfo)
	}
	if resp.UserInfo.IsPrivilege || resp.UserInfo.Privilege.State || resp.UserInfo.Privilege.Expire != 0 {
		t.Fatalf("expected empty privilege, got %+v", resp.UserInfo.Privilege)
	}
}

func TestUserInfoRespUnmarshalVipObjectPrivilege(t *testing.T) {
	raw := `{
		"state": true,
		"data": {
			"vip": 1,
			"expire": 1800000000,
			"is_privilege": true,
			"privilege": {
				"start": 1700000000,
				"expire": 1899999999,
				"state": true,
				"mark": "1"
			},
			"user_name": "主号",
			"user_id": 888888
		}
	}`

	var resp UserInfoResp
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal vip UserInfoResp failed: %v", err)
	}
	if !resp.UserInfo.Privilege.State || resp.UserInfo.Privilege.Expire != 1899999999 || resp.UserInfo.Privilege.Mark != 1 {
		t.Fatalf("unexpected privilege: %+v", resp.UserInfo.Privilege)
	}
}

func TestUserInfoRespUnmarshalErrorArrayData(t *testing.T) {
	raw := `{"state": false, "errno": 99, "error": "not login", "data": []}`
	var resp UserInfoResp
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal error UserInfoResp with array data failed: %v", err)
	}
	if resp.State {
		t.Fatalf("expected state=false")
	}
}

func TestInfoResponseUnmarshalPHPEmptyArrays(t *testing.T) {
	raw := `{
		"state": true,
		"data": {
			"space_info": {
				"all_total": {"size": 16106127360, "size_format": "15GB"},
				"all_remain": {"size": 10737418240, "size_format": "10GB"},
				"all_use": {"size": 5368709120, "size_format": "5GB"}
			},
			"login_devices_info": {
				"last": [],
				"list": []
			},
			"imei_info": []
		}
	}`

	var resp InfoResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("unmarshal InfoResponse with PHP empty arrays failed: %v", err)
	}
	if int64(resp.Data.SpaceInfo.AllTotal.Size) != 16106127360 {
		t.Fatalf("unexpected total size: %v", resp.Data.SpaceInfo.AllTotal.Size)
	}
}
