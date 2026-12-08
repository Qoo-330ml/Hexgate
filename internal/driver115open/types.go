package driver115open

import (
	"encoding/json"
	"strconv"
)

type openInt64 int64

func (v *openInt64) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == "null" {
		*v = 0
		return nil
	}
	if data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		if s == "" {
			*v = 0
			return nil
		}
		i, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return err
		}
		*v = openInt64(i)
		return nil
	}
	var i int64
	if err := json.Unmarshal(data, &i); err != nil {
		return err
	}
	*v = openInt64(i)
	return nil
}

type openBool bool

func (v *openBool) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || string(data) == "null" {
		*v = false
		return nil
	}
	if data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		*v = openBool(s == "1" || s == "true")
		return nil
	}
	var b bool
	if err := json.Unmarshal(data, &b); err == nil {
		*v = openBool(b)
		return nil
	}
	var i int64
	if err := json.Unmarshal(data, &i); err != nil {
		return err
	}
	*v = openBool(i != 0)
	return nil
}

type authResp struct {
	State   int    `json:"state"`
	Code    int    `json:"code"`
	Message string `json:"message"`
	Error   string `json:"error"`
	Errno   int    `json:"errno"`
}

func (r *authResp) IsOk() bool {
	return r.Code == 0 && r.Error == ""
}

func (r *authResp) GetMsg() string {
	if r.Message != "" {
		return r.Message
	}
	return r.Error
}

type apiResp struct {
	State   bool   `json:"state"`
	Code    int64  `json:"code"`
	Message string `json:"message"`
}

func (r *apiResp) IsOk() bool {
	return r.State
}

func (r *apiResp) GetMsg() string {
	return r.Message
}

type authDeviceCodeResp struct {
	authResp
	CodeVerifier string
	Data         struct {
		UID    string `json:"uid"`
		Time   int64  `json:"time"`
		QRCode string `json:"qrcode"`
		Sign   string `json:"sign"`
	} `json:"data"`
}

type qrCodeStatusResp struct {
	authResp
	Data struct {
		Msg     string `json:"msg"`
		Status  int    `json:"status"`
		Version string `json:"version"`
	} `json:"data"`
}

type codeToTokenResp struct {
	authResp
	Data struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		OpenID       string `json:"open_id"`
	} `json:"data"`
}

type cookieAuthDeviceCodeResp struct {
	authResp
	Data struct {
		UID    string `json:"uid"`
		Time   int64  `json:"time"`
		QRCode string `json:"qrcode"`
		Sign   string `json:"sign"`
	} `json:"data"`
}

type cookieQRCodeActionResp struct {
	State   openBool `json:"state"`
	Code    int      `json:"code"`
	Message string   `json:"message"`
	Error   string   `json:"error"`
	Errno   int      `json:"errno"`
	Data    struct {
		Msg    string `json:"msg"`
		Key    string `json:"key"`
		UID    string `json:"uid"`
		Client int    `json:"client"`
	} `json:"data"`
}

func (r *cookieQRCodeActionResp) IsOk() bool {
	return bool(r.State) && r.Code == 0 && r.Error == ""
}

func (r *cookieQRCodeActionResp) GetMsg() string {
	if r.Message != "" {
		return r.Message
	}
	if r.Error != "" {
		return r.Error
	}
	return r.Data.Msg
}

type refreshTokenResp struct {
	authResp
	Data struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	} `json:"data"`
}

type authCodeToTokenResp struct {
	authResp
	Data struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		OpenID       string `json:"open_id"`
	} `json:"data"`
}

type userInfoData struct {
	UserID      int64  `json:"user_id"`
	UserName    string `json:"user_name"`
	FaceS       string `json:"user_face_s"`
	FaceM       string `json:"user_face_m"`
	FaceL       string `json:"user_face_l"`
	RtSpaceInfo struct {
		AllTotal  rtSpaceItem `json:"all_total"`
		AllRemain rtSpaceItem `json:"all_remain"`
		AllUse    rtSpaceItem `json:"all_use"`
	} `json:"rt_space_info"`
	VipInfo struct {
		Expire    int64  `json:"expire"`
		LevelName string `json:"level_name"`
	} `json:"vip_info"`
}

type userInfoResp struct {
	apiResp
	Data userInfoData `json:"data"`
}

type userInfoRespArray struct {
	apiResp
	Data []userInfoData `json:"data"`
}

type rtSpaceItem struct {
	Size       int64  `json:"size"`
	SizeFormat string `json:"size_format"`
}

type openFile struct {
	Fid   string `json:"fid"`
	Fn    string `json:"fn"`
	Fp    string `json:"fp"`
	Fs    int64  `json:"fs"`
	Fc    string `json:"fc"`
	Sha1  string `json:"sha1"`
	PC    string `json:"pc"`
	UTime int64  `json:"utime"`
	CTime int64  `json:"ctime"`
}

func (f openFile) IsDir() bool {
	return f.Fc == "0"
}

type getFilesResp struct {
	apiResp
	Count  openInt64  `json:"count"`
	Data   []openFile `json:"data"`
	Offset openInt64  `json:"offset"`
	Limit  openInt64  `json:"limit"`
}

type getFolderInfoResp struct {
	apiResp
	Data struct {
		Fid   string `json:"fid"`
		Fn    string `json:"fn"`
		Fp    string `json:"fp"`
		Fs    int64  `json:"fs"`
		Fc    string `json:"fc"`
		UTime int64  `json:"utime"`
	} `json:"data"`
}

func (r getFolderInfoResp) IsDir() bool {
	return r.Data.Fc == "0"
}

type mkdirResp struct {
	apiResp
	Data struct {
		Fid string `json:"fid"`
		Fn  string `json:"fn"`
	} `json:"data"`
}

type downURLResp struct {
	apiResp
	Data map[string]struct {
		FileName string `json:"file_name"`
		FileSize int64  `json:"file_size"`
		PickCode string `json:"pick_code"`
		Sha1     string `json:"sha1"`
		URL      struct {
			URL string `json:"url"`
		} `json:"url"`
	} `json:"data"`
}

type videoPlayResp struct {
	apiResp
	Data struct {
		VideoURL []struct {
			URL        string `json:"url"`
			Definition int    `json:"definition"`
		} `json:"video_url"`
	} `json:"data"`
}

type copyReq struct {
	Pid  string   `json:"pid"`
	Fids []string `json:"fids"`
}

type moveReq struct {
	Pid  string   `json:"pid"`
	Fids []string `json:"fids"`
}

type delFileReq struct {
	Fids []string `json:"fids"`
}

type updateFileReq struct {
	Fid      string `json:"fid"`
	FileName string `json:"file_name"`
}

type searchFilesResp struct {
	apiResp
	Count  openInt64  `json:"count"`
	Data   []openFile `json:"data"`
	Offset openInt64  `json:"offset"`
	Limit  openInt64  `json:"limit"`
}

type uploadGetTokenResp struct {
	apiResp
	Data struct {
		Token string `json:"token"`
	} `json:"data"`
}

type uploadInitReq struct {
	Pid      string `json:"pid"`
	FileName string `json:"file_name"`
	FileSize int64  `json:"file_size"`
	Sha1     string `json:"sha1"`
	Token    string `json:"token"`
}

type uploadInitResp struct {
	apiResp
	Data ossUploadData `json:"data"`
}

type ossUploadData struct {
	UploadType int    `json:"upload_type"`
	Fid        string `json:"fid"`
	ObjectID   string `json:"object_id"`
	Bucket     string `json:"bucket"`
	ObjectName string `json:"object_name"`
	Endpoint   string `json:"endpoint"`
	Callback   string `json:"callback"`
	Token      string `json:"token"`
	OSSID      string `json:"oss_id"`
}

type uploadResumeReq struct {
	Pid      string `json:"pid"`
	FileName string `json:"file_name"`
	FileSize int64  `json:"file_size"`
	Sha1     string `json:"sha1"`
	Token    string `json:"token"`
}

type uploadResumeResp struct {
	apiResp
	Data struct {
		UploadType int    `json:"upload_type"`
		Fid        string `json:"fid"`
		ObjectID   string `json:"object_id"`
		Bucket     string `json:"bucket"`
		ObjectName string `json:"object_name"`
		Endpoint   string `json:"endpoint"`
		Callback   string `json:"callback"`
		Token      string `json:"token"`
	} `json:"data"`
}
