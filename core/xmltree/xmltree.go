// Package xmltree 把设备返回的小段 XML 读成树，按本地名查找元素，不区分命名空间前缀和大小写。
package xmltree

import (
	"bytes"
	"encoding/xml"
	"io"
	"iter"
	"strings"
)

// Node 一个 XML 元素。所有方法都可以在 nil 上调用，缺失的元素等同于空内容。
type Node struct {
	XMLName  xml.Name
	Content  string  `xml:",chardata"`
	Children []*Node `xml:",any"`
}

// Parse 解析文档并返回根元素。设备声明的编码常与实际不符，一律按 UTF-8 读取，无效字节替换为 U+FFFD。
func Parse(data []byte) (*Node, error) {
	d := xml.NewDecoder(bytes.NewReader(bytes.ToValidUTF8(data, []byte("\uFFFD"))))
	d.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	root := new(Node)
	if err := d.Decode(root); err != nil {
		return nil, err
	}
	return root, nil
}

// Name 返回元素的本地名。
func (n *Node) Name() string {
	if n == nil {
		return ""
	}
	return n.XMLName.Local
}

// Text 返回元素自身的文本，去掉首尾空白。
func (n *Node) Text() string {
	if n == nil {
		return ""
	}
	return strings.TrimSpace(n.Content)
}

// Child 返回第一个同名的直接子元素。
func (n *Node) Child(name string) *Node {
	if n == nil {
		return nil
	}
	for _, c := range n.Children {
		if strings.EqualFold(c.XMLName.Local, name) {
			return c
		}
	}
	return nil
}

// Find 按文档顺序返回第一个同名元素，包含自身。
func (n *Node) Find(name string) *Node {
	if n == nil || strings.EqualFold(n.XMLName.Local, name) {
		return n
	}
	for _, c := range n.Children {
		if found := c.Find(name); found != nil {
			return found
		}
	}
	return nil
}

// All 按文档顺序返回全部同名元素，包含自身。
func (n *Node) All(name string) iter.Seq[*Node] {
	return func(yield func(*Node) bool) {
		for c := range n.descendants() {
			if strings.EqualFold(c.XMLName.Local, name) && !yield(c) {
				return
			}
		}
	}
}

// Leaves 按文档顺序返回没有子元素的元素，包含自身。
func (n *Node) Leaves() iter.Seq[*Node] {
	return func(yield func(*Node) bool) {
		for c := range n.descendants() {
			if len(c.Children) == 0 && !yield(c) {
				return
			}
		}
	}
}

func (n *Node) descendants() iter.Seq[*Node] {
	return func(yield func(*Node) bool) { n.walk(yield) }
}

func (n *Node) walk(yield func(*Node) bool) bool {
	if n == nil {
		return true
	}
	if !yield(n) {
		return false
	}
	for _, c := range n.Children {
		if !c.walk(yield) {
			return false
		}
	}
	return true
}
