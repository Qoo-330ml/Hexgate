package sdk

import "encoding/json"

// GetInfo get space info and login device info.
func (c *Pan115Client) GetInfo() (InfoData, error) {
	result := InfoResponse{}
	req := c.NewRequest().
		SetResult(&result).
		ForceContentType("application/json;charset=UTF-8")

	resp, err := req.Get(ApiFileIndexInfo)

	if err = CheckErr(err, &result, resp); err != nil {
		return InfoData{}, err
	}
	return result.Data, nil
}

type InfoResponse struct {
	BasicResp
	Data InfoData `json:"data"`
}

type InfoData struct {
	SpaceInfo        SpaceInfo        `json:"space_info"`
	LoginDevicesInfo LoginDevicesInfo `json:"login_devices_info"`
	ImeiInfo         json.RawMessage  `json:"imei_info"`
}

func (d *InfoData) UnmarshalJSON(b []byte) error {
	if isPHPEmptyObjectToken(b) {
		*d = InfoData{}
		return nil
	}
	type infoDataAlias InfoData
	var aux infoDataAlias
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	*d = InfoData(aux)
	return nil
}

type TotalSize struct {
	Size       float64 `json:"size"`
	SizeFormat string  `json:"size_format"`
}

type RemainSize struct {
	Size       float64 `json:"size"`
	SizeFormat string  `json:"size_format"`
}

type UseSize struct {
	Size       float64 `json:"size"`
	SizeFormat string  `json:"size_format"`
}

type SpaceInfo struct {
	AllTotal  TotalSize  `json:"all_total"`
	AllRemain RemainSize `json:"all_remain"`
	AllUse    UseSize    `json:"all_use"`
}

func (s *SpaceInfo) UnmarshalJSON(b []byte) error {
	if isPHPEmptyObjectToken(b) {
		*s = SpaceInfo{}
		return nil
	}
	type spaceInfoAlias SpaceInfo
	var aux spaceInfoAlias
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	*s = SpaceInfo(aux)
	return nil
}

type LastDevice struct {
	IP       string `json:"ip"`
	Device   string `json:"device"`
	DeviceID string `json:"device_id"`
	Network  string `json:"network"`
	Os       string `json:"os"`
	City     string `json:"city"`
	Utime    int    `json:"utime"`
}

func (l *LastDevice) UnmarshalJSON(b []byte) error {
	if isPHPEmptyObjectToken(b) {
		*l = LastDevice{}
		return nil
	}
	type lastDeviceAlias LastDevice
	var aux lastDeviceAlias
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	*l = LastDevice(aux)
	return nil
}

type Device struct {
	IsCurrent int    `json:"is_current"`
	Ssoent    string `json:"ssoent"`
	Utime     int    `json:"utime"`
	Device    string `json:"device"`
	Name      string `json:"name"`
	Icon      string `json:"icon"`
	Desc      string `json:"desc"`
	IP        string `json:"ip"`
	City      string `json:"city"`
	IsUnusual int    `json:"is_unusual"`
}

type LoginDevicesInfo struct {
	Last LastDevice `json:"last"`
	List []Device   `json:"list"`
}

func (l *LoginDevicesInfo) UnmarshalJSON(b []byte) error {
	if isPHPEmptyObjectToken(b) {
		*l = LoginDevicesInfo{}
		return nil
	}
	type loginDevicesInfoAlias LoginDevicesInfo
	var aux loginDevicesInfoAlias
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	*l = LoginDevicesInfo(aux)
	return nil
}
