package main

import (
	"fmt"
	"strconv"
	"strings"

	gnet "github.com/goccy/go-linux/net"
)

// hostRule 是 -allow / -deny 的一筆：host[:port[,port...]]。
// host 可以是網域（*.example.com）、IP、CIDR（10.0.0.0/8）。
type hostRule struct {
	host  string
	ports []int
}

type hostRules []hostRule

func (r *hostRules) String() string { return fmt.Sprint(*r) }

func (r *hostRules) Set(s string) error {
	rule := hostRule{host: s}
	// 切出 port：
	//   [IPv6]:443   方括號後面的是 port
	//   host:443     剛好一個冒號
	//   2001:db8::1  多個冒號又沒方括號 = 單純的 IPv6，沒有 port
	host, list := "", ""
	switch {
	case strings.HasPrefix(s, "["):
		end := strings.Index(s, "]")
		if end < 0 {
			return fmt.Errorf("%q：缺少 ]", s)
		}
		host, list = s[1:end], strings.TrimPrefix(s[end+1:], ":")
	case strings.Count(s, ":") == 1:
		host, list, _ = strings.Cut(s, ":")
	default:
		host = s
	}
	rule.host = host
	if list != "" {
		ports, err := parsePorts(list)
		if err != nil {
			return fmt.Errorf("%q：%w", s, err)
		}
		rule.ports = ports
	}
	if rule.host == "" {
		return fmt.Errorf("%q：缺少主機", s)
	}
	*r = append(*r, rule)
	return nil
}

func parsePorts(list string) ([]int, error) {
	var ports []int
	for p := range strings.SplitSeq(list, ",") {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("port %q 不合法", p)
		}
		ports = append(ports, n)
	}
	return ports, nil
}

// publish 是 -p 的一筆：[hostIP:]hostPort:guestPort[/udp]。
type publish struct {
	network string // tcp 或 udp
	host    string // 主機監聽位址
	guest   string // VM 裡的位址
}

type publishes []publish

func (p *publishes) String() string { return fmt.Sprint(*p) }

func (p *publishes) Set(s string) error {
	pub := publish{network: "tcp"}
	spec := s
	if before, proto, ok := strings.Cut(spec, "/"); ok {
		if proto != "tcp" && proto != "udp" {
			return fmt.Errorf("-p %q：協定只能是 tcp 或 udp", s)
		}
		spec, pub.network = before, proto
	}
	parts := strings.Split(spec, ":")
	// 和 docker 不同：沒寫主機 IP 時只聽 127.0.0.1，不對整個區網開放。
	hostIP := "127.0.0.1"
	switch len(parts) {
	case 2:
	case 3:
		hostIP, parts = parts[0], parts[1:]
	default:
		return fmt.Errorf("-p %q：格式是 [主機IP:]主機port:VM port[/udp]", s)
	}
	for _, port := range parts {
		if _, err := parsePorts(port); err != nil && port != "0" {
			return fmt.Errorf("-p %q：%w", s, err)
		}
	}
	pub.host = hostIP + ":" + parts[0]
	pub.guest = "127.0.0.1:" + parts[1]
	*p = append(*p, pub)
	return nil
}

// networkRules 把旗標轉成 go-linux 的規則。allowPrivate 套用在每一條 allow 上。
func networkRules(all bool, allows, denies hostRules, allowPrivate bool) ([]*gnet.AllowPolicy, []*gnet.DenyPolicy) {
	var allow []*gnet.AllowPolicy
	if all {
		allow = append(allow, gnet.AllowAll())
	}
	for _, r := range allows {
		a := gnet.Allow(r.host)
		if len(r.ports) > 0 {
			a = a.Port(r.ports...)
		}
		allow = append(allow, a)
	}
	if allowPrivate {
		for i, a := range allow {
			allow[i] = a.AllowPrivateIP()
		}
	}
	var deny []*gnet.DenyPolicy
	for _, r := range denies {
		d := gnet.Deny(r.host)
		if len(r.ports) > 0 {
			d = d.Port(r.ports...)
		}
		deny = append(deny, d)
	}
	return allow, deny
}
