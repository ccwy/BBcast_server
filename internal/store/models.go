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
	Model     string    `json:"model"`
	SDK       int       `json:"sdk"`
	PubKeyB64 string    `json:"pubKey"`
	Online    bool      `json:"online"`
	LastSeen  time.Time `json:"lastSeen"`
	CreatedAt time.Time `json:"createdAt"`
	Revoked   bool      `json:"revoked"`
	// DiagOff 设备端「诊断日志」入口被服务端隐藏（日志本身始终记录并上报）。零值 false = 显示（首次安装默认显示），
	// 用「关闭」而不是「开启」作为存储语义，历史设备升级后仍然是开启状态。
	DiagOff bool `json:"diagOff"`
	// AutoStart 开机自启配置：-1 未知（设备从未上报）、0 关闭、1 开启。
	// 设备上报的 state.dev.autoStart 会落库，服务端重启或设备离线后仍能看到上次配置。
	AutoStart int `json:"autoStart"`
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
