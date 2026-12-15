package store

import "time"

type User struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenantId"`
	Username  string    `json:"username"`
	PwdHash   string    `json:"pwdHash"`
	Salt      string    `json:"salt"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"createdAt"`
}

type Device struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenantId"`
	Name      string    `json:"name"`
	Brand     string    `json:"brand"`
	Model     string    `json:"model"`
	System    string    `json:"system"`
	Arch      string    `json:"arch"`
	SDK       int       `json:"sdk"`
	PubKeyB64 string    `json:"pubKey"`
	Online    bool      `json:"online"`
	LastSeen  time.Time `json:"lastSeen"`
	CreatedAt time.Time `json:"createdAt"`
	Revoked   bool      `json:"revoked"`
	// DiagOff 设备端「诊断日志」入口是否被隐藏（日志本身始终记录并上报）。
	// 客户端首次安装默认隐藏入口，只有入网失败时才本地显示；服务端不主动下发时会话里保持客户端自己的选择。
	DiagOff bool `json:"diagOff"`
	// DiagSet 服务端是否「显式」设置过这个开关。未设置过（false）时握手不下发 cfg，
	// 避免每次连接都把客户端本地隐藏的入口又打开；用户在「设备状态」里拨动过开关后才变为 true。
	DiagSet bool `json:"diagSet"`
	// AutoStart 开机自启配置：-1 未知（设备从未上报）、0 关闭、1 开启。
	// 设备上报的 state.dev.autoStart 会落库，服务端重启或设备离线后仍能看到上次配置。
	AutoStart int `json:"autoStart"`
	// AutoStartDesired/Pending 服务端全局下发的开机自启期望值：离线落库，握手 cfg 下发，
	// 设备上报匹配后清 Pending；之后设备本地改动不再被旧期望顶掉。
	AutoStartDesired bool   `json:"autoStartDesired"`
	AutoStartPending bool   `json:"autoStartPending"`
	ServerAddr       string `json:"serverAddr"`
	AddrInputShow    bool   `json:"addrInputShow"`
	AddrInputSet     bool   `json:"addrInputSet"`
	// CertPickShow/Set 客户端「证书选择框」显隐（服务端控制，同 AddrInput 两层逻辑）
	CertPickShow bool `json:"certPickShow"`
	CertPickSet  bool `json:"certPickSet"`
}
type ServerAddrChange struct {
	ID        int64     `json:"id"`
	TenantID  string    `json:"tenantId"`
	DeviceID  string    `json:"deviceId"`
	OldAddr   string    `json:"oldAddr"`
	NewAddr   string    `json:"newAddr"`
	Source    string    `json:"source"`
	Actor     string    `json:"actor"`
	CreatedAt time.Time `json:"createdAt"`
}

type EnrollCode struct {
	CodeHash  string    `json:"codeHash"`
	TenantID  string    `json:"tenantId"`
	ExpiresAt time.Time `json:"expiresAt"`
	Used      bool      `json:"used"`
	CreatedAt time.Time `json:"createdAt"`
}

type ServerKey struct {
	ID         string    `json:"id"`
	TenantID   string    `json:"tenantId"`
	Algo       string    `json:"algo"`
	PublicB64  string    `json:"public"`
	PrivateB64 string    `json:"private"`
	CreatedAt  time.Time `json:"createdAt"`
}

type Artifact struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenantId"`
	SHA256    string    `json:"sha256"`
	Size      int64     `json:"size"`
	Name      string    `json:"name"`
	Pkg       string    `json:"pkg"`
	VerName   string    `json:"verName"`
	CreatedAt time.Time `json:"createdAt"`
	CreatedBy string    `json:"createdBy"`
}

type PushRecord struct {
	ID         string    `json:"id"`
	TenantID   string    `json:"tenantId"`
	DeviceID   string    `json:"deviceId"`
	ArtifactID string    `json:"artifactId"`
	Name       string    `json:"name"`
	Size       int64     `json:"size"`
	Status     string    `json:"status"`
	Note       string    `json:"note"`
	Silent     bool      `json:"silent"`
	CreatedAt  time.Time `json:"createdAt"`
}

// Location 设备最近一次上报的定位（内存态，供定位管理页展示）。
type Location struct {
	DeviceID  string    `json:"deviceId"`
	TenantID  string    `json:"tenantId"`
	Lat       float64   `json:"lat"`
	Lng       float64   `json:"lng"`
	Accuracy  float64   `json:"accuracy"`
	Provider  string    `json:"provider"`
	UpdatedAt time.Time `json:"updatedAt"`
}

const (
	PushPending     = "PENDING"
	PushConfirm     = "CONFIRMING"
	PushQueued      = "QUEUED"
	PushUploaded    = "UPLOADED"
	PushDownloading = "DOWNLOADING"
	PushDownloaded  = "DOWNLOADED"
	PushInstalling  = "INSTALLING"
	PushInstalled   = "INSTALLED"
	PushFailed      = "FAILED"
	PushCanceled    = "CANCELED"
)

// LocationTrack 服务端轨迹记录。轨迹在服务端持续采样/落库，浏览器关闭也不会中断。
type LocationTrack struct {
	ID         string    `json:"id"`
	TenantID   string    `json:"tenantId"`
	DeviceID   string    `json:"deviceId"`
	Name       string    `json:"name"`
	StartName  string    `json:"startName"`
	EndName    string    `json:"endName"`
	Status     string    `json:"status"` // RECORDING / FINISHED
	DistanceM  float64   `json:"distanceM"`
	PointCount int       `json:"pointCount"`
	StartLat   float64   `json:"startLat"`
	StartLng   float64   `json:"startLng"`
	EndLat     float64   `json:"endLat"`
	EndLng     float64   `json:"endLng"`
	StartedAt  time.Time `json:"startedAt"`
	EndedAt    time.Time `json:"endedAt"`
	CreatedAt  time.Time `json:"createdAt"`
}

// LocationTrackPoint 轨迹采样点，保存设备上报的 WGS-84 原始坐标。
type LocationTrackPoint struct {
	ID         int64     `json:"id"`
	TrackID    string    `json:"trackId"`
	Lat        float64   `json:"lat"`
	Lng        float64   `json:"lng"`
	Accuracy   float64   `json:"accuracy"`
	Provider   string    `json:"provider"`
	RecordedAt time.Time `json:"recordedAt"`
}

const (
	TrackRecording = "RECORDING"
	TrackFinished  = "FINISHED"
)
