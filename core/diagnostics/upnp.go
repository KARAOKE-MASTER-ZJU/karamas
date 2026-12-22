package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"karamas/core/xmltree"
)

// DescribeDevice 读取设备描述。请求或解析失败时原因写入 Response.Error。
func DescribeDevice(ctx context.Context, location string) (*DeviceInfo, error) {
	u, err := parseURL(location)
	if err != nil {
		return nil, err
	}
	response := exchange{method: http.MethodGet, url: u, label: location, device: true}.send(ctx)
	services, err := parseDevice(response)
	if err != nil {
		response.fail(err)
		services = []Service{}
	}
	return &DeviceInfo{Response: *response, Services: services}, nil
}

func parseDevice(r *Response) ([]Service, error) {
	root, err := xmltree.Parse([]byte(r.Raw))
	if err != nil {
		return nil, err
	}
	device := root.Child("device")
	if device == nil {
		return nil, errors.New("响应缺少 device")
	}
	r.Fields = fields(device)
	address := root.Child("URLBase").Text()
	if address == "" {
		address = r.URL
	}
	base, err := parseURL(address)
	if err != nil {
		return nil, err
	}
	services := []Service{}
	for node := range device.All("service") {
		service := Service{ServiceType: node.Child("serviceType").Text(), ServiceID: node.Child("serviceId").Text()}
		for name, target := range map[string]*string{"SCPDURL": &service.SCPDURL, "controlURL": &service.ControlURL, "eventSubURL": &service.EventSubURL} {
			value := node.Child(name).Text()
			if value == "" {
				continue
			}
			u, err := base.Parse(value)
			if err == nil {
				u, err = parseURL(u.String())
			}
			if err != nil {
				return nil, fmt.Errorf("服务地址无效：%s", value)
			}
			*target = u.String()
		}
		services = append(services, service)
	}
	return services, nil
}

// fields 返回直接子元素中的文本字段。
func fields(node *xmltree.Node) map[string]string {
	out := make(map[string]string)
	for _, c := range node.Children {
		if len(c.Children) == 0 {
			out[c.Name()] = c.Content
		}
	}
	return out
}

// DescribeService 读取一项服务的描述。
func DescribeService(ctx context.Context, location, serviceID string) (*ServiceInfo, error) {
	_, info, err := describeService(ctx, location, serviceID)
	return info, err
}

func describeService(ctx context.Context, location, serviceID string) (*Service, *ServiceInfo, error) {
	device, err := DescribeDevice(ctx, location)
	if err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(device.Services, func(s Service) bool { return s.ServiceID == serviceID })
	if i < 0 {
		if device.Response.Error != nil {
			return nil, nil, errors.New(*device.Response.Error)
		}
		return nil, nil, fmt.Errorf("设备未返回服务：%s", serviceID)
	}
	service := &device.Services[i]
	u, err := parseURL(service.SCPDURL)
	if err != nil {
		return nil, nil, err
	}
	response := exchange{method: http.MethodGet, url: u, label: service.SCPDURL, device: true}.send(ctx)
	info := &ServiceInfo{Actions: []Action{}, StateVariables: []StateVariable{}}
	if err := info.parse(response.Raw); err != nil {
		response.fail(err)
	}
	info.Response = *response
	return service, info, nil
}

func (s *ServiceInfo) parse(raw string) error {
	root, err := xmltree.Parse([]byte(raw))
	if err != nil {
		return err
	}
	if root.Name() != "scpd" {
		return errors.New("响应缺少 scpd")
	}
	for node := range root.All("action") {
		action := Action{Name: node.Child("name").Text(), Arguments: []Argument{}}
		for arg := range node.All("argument") {
			action.Arguments = append(action.Arguments, Argument{
				Name:                 arg.Child("name").Text(),
				Direction:            arg.Child("direction").Text(),
				RelatedStateVariable: arg.Child("relatedStateVariable").Text(),
			})
		}
		s.Actions = append(s.Actions, action)
	}
	for node := range root.All("stateVariable") {
		variable := StateVariable{
			Name:          node.Child("name").Text(),
			DataType:      node.Child("dataType").Text(),
			DefaultValue:  node.Child("defaultValue").Text(),
			AllowedValues: []string{},
			Minimum:       node.Find("minimum").Text(),
			Maximum:       node.Find("maximum").Text(),
			Step:          node.Find("step").Text(),
		}
		for value := range node.All("allowedValue") {
			variable.AllowedValues = append(variable.AllowedValues, value.Text())
		}
		s.StateVariables = append(s.StateVariables, variable)
	}
	return nil
}

var xmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;")

// soap 调用服务动作，args 依次为参数名和值，值由本函数转义。
func (s *Service) soap(ctx context.Context, action string, args ...string) (*Response, error) {
	u, err := parseURL(s.ControlURL)
	if err != nil {
		return nil, err
	}
	var arguments strings.Builder
	for pair := range slices.Chunk(args, 2) {
		fmt.Fprintf(&arguments, "<%s>%s</%[1]s>", pair[0], xmlEscaper.Replace(pair[1]))
	}
	response := exchange{
		method:  http.MethodPost,
		url:     u,
		label:   s.ControlURL,
		headers: []string{"Content-Type", "text/xml; charset=utf-8", "SOAPAction", fmt.Sprintf(`"%s#%s"`, s.ServiceType, action)},
		body: fmt.Sprintf(`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:%s xmlns:u="%s">%s</u:%[1]s></s:Body></s:Envelope>`,
			action, xmlEscaper.Replace(s.ServiceType), arguments.String()),
		device: true,
	}.send(ctx)
	if values, err := parseReply(response.Raw, action); err == nil {
		response.Fields = values
	} else {
		response.fail(err)
	}
	return response, nil
}

// parseReply 返回动作响应的字段；设备报告错误时返回错误说明中的各个字段。
func parseReply(raw, action string) (map[string]string, error) {
	root, err := xmltree.Parse([]byte(raw))
	if err != nil {
		return nil, err
	}
	body := root.Find("Body")
	if body == nil {
		return nil, errors.New("响应缺少 Body")
	}
	if len(body.Children) == 0 {
		return nil, errors.New("Body 为空")
	}
	switch reply := body.Children[0]; reply.Name() {
	case "Fault":
		values := make(map[string]string)
		for node := range reply.Leaves() {
			values[node.Name()] = node.Content
		}
		return values, nil
	case action + "Response":
		return fields(reply), nil
	default:
		return nil, errors.New("响应动作不匹配")
	}
}

// succeeded 报告设备是否接受了请求。
func (r *Response) succeeded() bool {
	_, fault := r.Fields["faultcode"]
	_, upnpError := r.Fields["errorCode"]
	return r.Error == nil && r.Status != nil && *r.Status/100 == 2 && !fault && !upnpError
}

var xmlName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)

// Query 调用设备声明的查询动作，参数须与声明一致。
func Query(ctx context.Context, location, serviceID, action string, args map[string]string) (*Response, error) {
	service, info, err := describeService(ctx, location, serviceID)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(info.Actions, func(a Action) bool { return a.Name == action })
	if i < 0 || !strings.HasPrefix(action, "Get") {
		return nil, errors.New("请选择设备提供的查询动作")
	}
	var ordered []string
	for _, arg := range info.Actions[i].Arguments {
		if arg.Direction != "in" {
			continue
		}
		value, ok := args[arg.Name]
		if !ok {
			return nil, errors.New("查询参数与设备声明不符")
		}
		// 名称来自设备，直接写入请求前须确认不含标记。
		if !xmlName.MatchString(arg.Name) {
			return nil, errors.New("动作或参数名称无效")
		}
		ordered = append(ordered, arg.Name, value)
	}
	if len(ordered) != 2*len(args) {
		return nil, errors.New("查询参数与设备声明不符")
	}
	if !xmlName.MatchString(action) {
		return nil, errors.New("动作或参数名称无效")
	}
	return service.soap(ctx, action, ordered...)
}
