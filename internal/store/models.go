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
	ID       string `json:"id"`
	TenantID string `json:"tenantId"`
	Name     string `json:"name"`
	// NameDesired/NamePending 设备名称期望值（数据库为真值）：网页改名落库，
	// 在线等设备保存确认后清 Pending，离线握手 cfg 下发、state 上报同名后清 Pending。
	// 老库迁移补列时 Pending=1、Desired 为空表示期望值就是 Name，首次上线同步客户端。
	NameDesired string `json:"nameDesired"`
	NamePending bool   `json:"namePending"`
	Brand       string `json:"brand"`
	Model       string `json:"model"`
	System      string `json:"system"`
	Arch        string `json:"arch"`
	SDK         int    `json:"sdk"`
	// AppVer 客户端版本（设备资料：入网/state 上报落库，设备管理页读库，离线也显示上次版本）
	AppVer    string    `json:"appVer"`
	PubKeyB64 string    `json:"pubKey"`
	Online    bool      `json:"online"`
	LastSeen  time.Time `json:"lastSeen"`
	CreatedAt time.Time `json:"createdAt"`
	Revoked   bool      `json:"revoked"`
	// RevokedSource 墓碑来源：enroll_rejected=入网审核拒绝拉黑，
	// device_deleted=删除已入网设备吊销，空=旧记录来源未知（不推测）。
	RevokedSource string `json:"revokedSource"`
	// RevokedAt 真拉黑时刻（审核拒绝/删除设备吊销时打点，黑名单按此倒序）。
	// 不能用 CreatedAt 代替：入网拒绝墓碑的 CreatedAt 恰是拉黑时刻，但
	// 删除设备墓碑的 CreatedAt 是原入网时间。旧记录无此值（零值）不推测。
	RevokedAt time.Time `json:"revokedAt"`
	// DiagOff 设备端「诊断日志」入口是否被隐藏（日志本身始终记录并上报），数据库真值。
	// 客户端首次安装默认隐藏、入网失败时本地显示；连上后每次握手按此值同步。
	DiagOff bool `json:"diagOff"`
	// DiagSet 服务端是否「显式」设置过这个开关（仅作记录/删除清理用）。
	// 诊断入口以数据库 DiagOff 为真值：每次握手都下发 cfg，设备从数据库拉取。
	DiagSet bool `json:"diagSet"`
	// AutoStart 开机自启配置：-1 未知（设备从未上报）、0 关闭、1 开启。
	// 设备上报的 state.dev.autoStart 会落库，服务端重启或设备离线后仍能看到上次配置。
	AutoStart int `json:"autoStart"`
	// AutoStartDesired/Pending 开机自启期望值（数据库为真值）：网页设置落库，
	// 在线立即推、离线握手 cfg 下发；设备上报匹配后清 Pending 并同步 Desired，
	// 设备本地改动经 state 上报回写数据库，不会被旧期望顶掉。
	AutoStartDesired bool `json:"autoStartDesired"`
	AutoStartPending bool `json:"autoStartPending"`
	// CalcStart 计算器启动开关：客户端启动默认进计算器页（开）还是主页（关）。
	// 默认开启：数据库 calc_start/calc_start_desired 为 NULL（空，不回填存量）
	// 即开启，内存里用 -1 表示空；只有明确关闭（0）才进主页。
	// CalcStart=设备上报实际值（-1 未上报），CalcStartDesired=网页期望值
	// （-1 未设置=默认开，握手不下发、客户端本地默认开），Pending=已改待确认。
	CalcStart        int  `json:"calcStart"`
	CalcStartDesired int  `json:"calcStartDesired"`
	CalcStartPending bool `json:"calcStartPending"`
	// CalcPassword 计算器返回主页密码：默认 123456789，数据库
	// calc_password/calc_password_desired 为 NULL（空，不回填存量）
	// 即默认密码，内存里用空串表示空。CalcPassword=设备上报实际值，
	// CalcPasswordDesired=网页期望值（空=未设置、握手不下发、客户端
	// 本地默认密码），Pending=已改待确认。密码只允许数字（计算器
	// 输入密码后按等号验证），见 ValidCalcPassword。
	CalcPassword        string `json:"calcPassword"`
	CalcPasswordDesired string `json:"calcPasswordDesired"`
	CalcPasswordPending bool   `json:"calcPasswordPending"`
	ServerAddr          string `json:"serverAddr"`
	AddrInputShow       bool   `json:"addrInputShow"`
	AddrInputSet        bool   `json:"addrInputSet"`
	// CertPickShow/Set 客户端「证书选择框」显隐（服务端控制，同 AddrInput 两层逻辑）
	CertPickShow bool `json:"certPickShow"`
	CertPickSet  bool `json:"certPickSet"`
	// Watchdogs 客户端看门狗开关期望值 JSON（稀疏子集，见 watchdogs.go），数据库真值。
	// 空串=从未上报也未设置，缺键=该键未设置：客户端默认全开但服务端不物化，
	// 握手只下发已知键；切勿用零值全关或默认全开覆盖未触碰键。
	Watchdogs string `json:"watchdogs"`
	// WatchdogsPending 网页改过、设备尚未上报确认；在线立即推 cfg，离线握手下发，
	// 上报与期望一致后清 Pending。
	WatchdogsPending bool `json:"watchdogsPending"`
	// DiagPending/AddrInputPending/CertPickPending/ServerAddrPending 管理员改过、
	// 设备尚未上报确认。期望值本身（DiagOff/显隐/ServerAddr）长期保留并在每次
	// 握手下发，不能拿它判待完成任务：ServerAddr 还会被客户端上报自动回写，
	// 已生效后离线会误报。老库补列默认 0，存量已生效期望不进任务列表。
	DiagPending       bool `json:"diagPending"`
	AddrInputPending  bool `json:"addrInputPending"`
	CertPickPending   bool `json:"certPickPending"`
	ServerAddrPending bool `json:"serverAddrPending"`
	// PendingTimes 各待确认期望的产生时刻 JSON（kind->UnixMilli，kind 同任务弹窗）：
	// 任务弹窗时间列用。UpdateDevice 按 pending 标志/期望值变化自动打点、确认后清除，
	// 调用方不要手工维护；老库/存量 pending 无时刻时为空，弹窗显示 —。
	PendingTimes string `json:"pendingTimes"`
}

// 墓碑来源（黑名单区区分入网拒绝与删除设备）。
const (
	RevokedSourceEnrollRejected = "enroll_rejected"
	RevokedSourceDeviceDeleted  = "device_deleted"
)

// DefaultCalcPassword 计算器默认密码：字段为空时按此密码。
const DefaultCalcPassword = "123456789"

// ValidCalcPassword 密码规则：最多 15 位、只能 0-9、不能 0 开头
// （首位 1-9、总长 1-15）。计算器输入 0 后再输数字会替换掉 0，
// 前导零无法原样输入，设了就永远输不对。
func ValidCalcPassword(s string) bool {
	if len(s) == 0 || len(s) > 15 {
		return false
	}
	if s[0] == '0' {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// EffectiveCalcPassword 前端回显口径：有待下发期望显示期望值，
// 否则上报实际值，实际为空（未上报）显示默认密码。
func (d Device) EffectiveCalcPassword() string {
	if d.CalcPasswordPending && d.CalcPasswordDesired != "" {
		return d.CalcPasswordDesired
	}
	if d.CalcPassword != "" {
		return d.CalcPassword
	}
	return DefaultCalcPassword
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
	// Persisted 本体已落 artifacts/ 且元数据入库（离线排队/跨重启补发）；
	// 在线推送只在内存/统一临时目录，重启即失效，不入库。
	Persisted bool `json:"-"`
}

type PushRecord struct {
	ID         string `json:"id"`
	TenantID   string `json:"tenantId"`
	DeviceID   string `json:"deviceId"`
	ArtifactID string `json:"artifactId"`
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	Status     string `json:"status"`
	Note       string `json:"note"`
	// Method 实际安装通道（设备回报）：adb/root/accessibility/manual/
	// self_no_action/system_silent/silent，空=尚未进入安装或旧记录未知。
	Method    string    `json:"method,omitempty"`
	Silent    bool      `json:"silent"`
	CreatedAt time.Time `json:"createdAt"`
	// UpdatedAt 最近一次状态变更时刻（落库）：取消重发窗口按取消时刻
	// （即状态变 CANCELED 的 UpdatedAt）算，不按创建时间——创建超
	// 24h 才取消的记录，取消帧丢失时上线仍须重发。老行无此列补 0，
	// 读出为零值时调用方回退 CreatedAt。
	UpdatedAt time.Time `json:"updatedAt"`
	// 下载进度（仅内存，设备 DOWNLOADING 时回报，不落库）：已下载字节与实时速度。
	Loaded int64 `json:"loaded,omitempty"`
	Speed  int64 `json:"speed,omitempty"`
	// ProgressAt 最近一次进度回报时间（仅内存）：回报停滞时读出速度归零，
	// 不冻结在停滞前数值（设备每 500ms 回报，超 1.5 秒无回报即视为停滞）。
	ProgressAt time.Time `json:"-"`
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
	PushWaiting     = "WAITING"
	PushInstalling  = "INSTALLING"
	PushInstalled   = "INSTALLED"
	PushFailed      = "FAILED"
	PushCanceled    = "CANCELED"
)

// 安装方式（实际通道）白名单：设备回报与状态帧补充共用，防任意字符串落库/下发。
const (
	PushMethodADB           = "adb"
	PushMethodRoot          = "root"
	PushMethodAccessibility = "accessibility"
	PushMethodManual        = "manual"
	PushMethodSelfNoAction  = "self_no_action"
	PushMethodSystemSilent  = "system_silent"
	PushMethodSilent        = "silent"
)

func ValidPushMethod(method string) bool {
	switch method {
	case PushMethodADB, PushMethodRoot, PushMethodAccessibility, PushMethodManual,
		PushMethodSelfNoAction, PushMethodSystemSilent, PushMethodSilent:
		return true
	}
	return false
}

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
