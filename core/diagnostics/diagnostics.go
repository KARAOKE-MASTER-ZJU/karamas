// Package diagnostics 提供设备描述、协议查询、播放和网络请求测试，不影响正在进行的投屏。
package diagnostics

import "karamas/core/model"

// Response 一次测试请求的实际请求和响应，JSON 字段名与页面约定一致。
type Response struct {
	// Time 发起请求的 Unix 毫秒时间戳。
	Time            int64             `json:"time"`
	URL             string            `json:"url"`
	Request         string            `json:"request"`
	ResponseHeaders string            `json:"responseHeaders"`
	ResponseURL     *string           `json:"responseUrl"`
	Status          *int              `json:"status"`
	ElapsedMS       int64             `json:"elapsedMs"`
	Fields          map[string]string `json:"fields"`
	Raw             string            `json:"raw"`
	Error           *string           `json:"error"`
}

// Service 设备描述中的一项服务。
type Service struct {
	ServiceType string `json:"serviceType"`
	ServiceID   string `json:"serviceId"`
	SCPDURL     string `json:"scpdUrl"`
	ControlURL  string `json:"controlUrl"`
	EventSubURL string `json:"eventSubUrl"`
}

// DeviceInfo 设备描述及其服务。
type DeviceInfo struct {
	Response Response  `json:"response"`
	Services []Service `json:"services"`
}

// StateVariable 服务描述中的状态变量。
type StateVariable struct {
	Name          string   `json:"name"`
	DataType      string   `json:"dataType"`
	DefaultValue  string   `json:"defaultValue"`
	AllowedValues []string `json:"allowedValues"`
	Minimum       string   `json:"minimum"`
	Maximum       string   `json:"maximum"`
	Step          string   `json:"step"`
}

// Argument 动作的一个参数。
type Argument struct {
	Name                 string `json:"name"`
	Direction            string `json:"direction"`
	RelatedStateVariable string `json:"relatedStateVariable"`
}

// Action 服务提供的一个动作。
type Action struct {
	Name      string     `json:"name"`
	Arguments []Argument `json:"arguments"`
}

// ServiceInfo 服务描述。
type ServiceInfo struct {
	Response       Response        `json:"response"`
	Actions        []Action        `json:"actions"`
	StateVariables []StateVariable `json:"stateVariables"`
}

// PlaybackTest 一次播放控制测试，字段按 Action 取用。
type PlaybackTest struct {
	// Action load、play、pause、stop、read、readVolume、seek 或 volume。
	Action  string       `json:"action"`
	SongURL string       `json:"songUrl"`
	Format  model.Format `json:"format"`
	Direct  bool         `json:"direct"`
	Seconds int          `json:"seconds"`
	Volume  int          `json:"volume"`
}

// State 一项功能的测试状态。
type State string

const (
	Running State = "running"
	Passed  State = "passed"
	Failed  State = "failed"
	// Undeclared 设备没有提供对应的服务。
	Undeclared State = "undeclared"
	Skipped    State = "skipped"
)

// FunctionCheck 自动测试中一项功能的进展。
type FunctionCheck struct {
	Title    string    `json:"title"`
	Service  string    `json:"service"`
	Action   string    `json:"action"`
	State    State     `json:"state"`
	Detail   string    `json:"detail"`
	Response *Response `json:"response"`
}
