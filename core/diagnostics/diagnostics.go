// Package diagnostics 提供设备描述、协议查询、播放和网络请求测试，不影响正在进行的投屏。
package diagnostics

import (
	"context"

	"karamas/core/model"
)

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

// DescribeDevice 读取设备描述。
func DescribeDevice(ctx context.Context, location string) (*DeviceInfo, error) { panic("未移植") }

// DescribeService 读取一项服务的描述。
func DescribeService(ctx context.Context, location, serviceID string) (*ServiceInfo, error) {
	panic("未移植")
}

// Query 调用服务动作并返回实际请求与响应。
func Query(ctx context.Context, location, serviceID, action string, args map[string]string) (*Response, error) {
	panic("未移植")
}

// Latency 测量一次请求的耗时，lan 表示目标是局域网设备。
func Latency(ctx context.Context, url string, lan bool) (*Response, error) { panic("未移植") }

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

// FunctionCheck 自动测试中一项功能的进展。
type FunctionCheck struct {
	Title   string `json:"title"`
	Service string `json:"service"`
	Action  string `json:"action"`
	// State running、passed、failed、undeclared 或 skipped。
	State    string    `json:"state"`
	Detail   string    `json:"detail"`
	Response *Response `json:"response"`
}

// Tester 在一台设备上执行播放测试，媒体由独立的本机服务提供。
type Tester struct{ Location string }

// NewTester 创建指定设备的测试器。
func NewTester(location string) *Tester { return &Tester{Location: location} }

// Execute 执行一次播放测试，返回期间的全部请求。
func (t *Tester) Execute(ctx context.Context, test PlaybackTest) ([]Response, error) {
	panic("未移植")
}

// TestFunctions 依次测试设备的各项功能，每次状态变化调用 onCheck，结束时停止播放。
func (t *Tester) TestFunctions(ctx context.Context, songURL string, onCheck func(FunctionCheck)) error {
	panic("未移植")
}

// Close 停止测试使用的媒体服务。
func (t *Tester) Close() {}
