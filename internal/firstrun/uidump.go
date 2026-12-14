// Package firstrun taps through browsers' first-run (onboarding) screens
// using `uiautomator dump` and a list of rules.
package firstrun

import (
	"encoding/xml"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Rect is a node's on-screen bounds.
type Rect struct{ X1, Y1, X2, Y2 int }

func (r Rect) Empty() bool        { return r.X2 <= r.X1 || r.Y2 <= r.Y1 }
func (r Rect) Center() (int, int) { return (r.X1 + r.X2) / 2, (r.Y1 + r.Y2) / 2 }
func (r Rect) String() string     { return fmt.Sprintf("[%d,%d][%d,%d]", r.X1, r.Y1, r.X2, r.Y2) }

// Node is one element of a uiautomator dump.
type Node struct {
	ID        string // resource-id
	Text      string
	Desc      string // content-desc
	Class     string
	Package   string
	Checkable bool
	Checked   bool
	Clickable bool
	Enabled   bool
	Bounds    Rect
}

// Describe is a short human-readable description for logs.
func (n Node) Describe() string {
	var parts []string
	if n.ID != "" {
		parts = append(parts, "id="+n.ID)
	}
	if n.Text != "" {
		parts = append(parts, strconv.Quote(n.Text))
	}
	if n.Desc != "" {
		parts = append(parts, "desc="+strconv.Quote(n.Desc))
	}
	if len(parts) == 0 {
		parts = append(parts, n.Class)
	}
	return strings.Join(parts, " ") + " " + n.Bounds.String()
}

type xmlNode struct {
	Attrs []xml.Attr `xml:",any,attr"`
	Nodes []xmlNode  `xml:"node"`
}

var boundsRe = regexp.MustCompile(`^\[(-?\d+),(-?\d+)\]\[(-?\d+),(-?\d+)\]$`)

// ParseDump parses uiautomator's XML into a flat list of nodes in document
// order (parents before children).
func ParseDump(data string) ([]Node, error) {
	i := strings.Index(data, "<hierarchy")
	if i < 0 {
		return nil, fmt.Errorf("no <hierarchy> in uiautomator output: %.120q", data)
	}
	data = data[i:]
	// `uiautomator dump /dev/stdout` appends "UI hierchary dumped to: ...".
	if j := strings.LastIndex(data, "</hierarchy>"); j >= 0 {
		data = data[:j+len("</hierarchy>")]
	}
	var root xmlNode
	if err := xml.Unmarshal([]byte(data), &root); err != nil {
		return nil, fmt.Errorf("parse uiautomator dump: %w", err)
	}
	var out []Node
	var walk func(xmlNode)
	walk = func(x xmlNode) {
		for _, c := range x.Nodes {
			out = append(out, toNode(c))
			walk(c)
		}
	}
	walk(root)
	return out, nil
}

func toNode(x xmlNode) Node {
	var n Node
	for _, a := range x.Attrs {
		switch a.Name.Local {
		case "resource-id":
			n.ID = a.Value
		case "text":
			n.Text = a.Value
		case "content-desc":
			n.Desc = a.Value
		case "class":
			n.Class = a.Value
		case "package":
			n.Package = a.Value
		case "checkable":
			n.Checkable = a.Value == "true"
		case "checked":
			n.Checked = a.Value == "true"
		case "clickable":
			n.Clickable = a.Value == "true"
		case "enabled":
			n.Enabled = a.Value == "true"
		case "bounds":
			if m := boundsRe.FindStringSubmatch(a.Value); m != nil {
				v := func(i int) int { n, _ := strconv.Atoi(m[i]); return n }
				n.Bounds = Rect{v(1), v(2), v(3), v(4)}
			}
		}
	}
	return n
}
