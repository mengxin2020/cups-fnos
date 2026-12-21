package main

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

// scanNetworkPrinters 主动扫描本机所在的私有网段，发现常见的网络打印端口。
// 只扫描 /24，跳过虚拟网卡，并限制总时长，避免对 NAS 网络造成明显影响。
func scanNetworkPrinters(subnet string) []discoveredPrinter {
	nets := localPrivateNetworks()
	if strings.TrimSpace(subnet) != "" {
		nets = nil
		s := strings.TrimSpace(subnet)
		if _, n, err := net.ParseCIDR(s); err == nil && n.IP.To4() != nil {
			ones, _ := n.Mask.Size()
			if ones >= 16 {
				nets = []*net.IPNet{n}
			}
		} else if ip := net.ParseIP(s); ip != nil && ip.To4() != nil {
			nets = []*net.IPNet{{IP: ip.To4(), Mask: net.CIDRMask(32, 32)}}
		}
	}
	if len(nets) == 0 {
		return []discoveredPrinter{}
	}
	if len(nets) > 2 {
		nets = nets[:2]
	}

	type target struct {
		ip   net.IP
		port int
	}
	targets := []target{}
	seenIP := map[string]bool{}
	localIPs := localIPv4Addresses()
	for _, n := range nets {
		for ip := n.IP.Mask(n.Mask).To4(); n.Contains(ip); ip = nextIP(ip) {
			if seenIP[ip.String()] || localIPs[ip.String()] {
				continue
			}
			seenIP[ip.String()] = true
			for _, port := range []int{631, 9100, 515} {
				targets = append(targets, target{ip: append(net.IP(nil), ip...), port: port})
			}
		}
	}
	if len(targets) > 900 {
		targets = targets[:900]
	}

	// 缓冲至少容纳全部目标：即使调用方因总时长兜底提前返回，worker 也不会阻塞在发送上导致 goroutine 泄漏
	resultCh := make(chan discoveredPrinter, len(targets)+64)
	jobs := make(chan target)
	var wg sync.WaitGroup
	workers := 96
	if len(targets) < workers {
		workers = len(targets)
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for t := range jobs {
				addr := net.JoinHostPort(t.ip.String(), fmt.Sprintf("%d", t.port))
				conn, err := net.DialTimeout("tcp", addr, 700*time.Millisecond)
				if err != nil {
					continue
				}
				_ = conn.Close()
				host := t.ip.String()
				base := strings.ReplaceAll(host, ".", "_")
				var scheme, uri, name, source string
				switch t.port {
				case 631:
					scheme = "ipp"
					uri = "ipp://" + host + ":631/ipp/print"
					name = "ipp_" + base
					source = "网络打印协议"
				case 9100:
					scheme = "socket"
					uri = "socket://" + host + ":9100"
					name = "socket_" + base
					source = "标准打印端口"
				case 515:
					scheme = "lpd"
					uri = "lpd://" + host + "/"
					name = "lpd_" + base
					source = "队列打印服务"
				default:
					continue
				}
				resultCh <- discoveredPrinter{URI: uri, Scheme: scheme, Host: host, Name: name, Source: source}
			}
		}()
	}

	go func() {
		for _, t := range targets {
			jobs <- t
		}
		close(jobs)
		wg.Wait()
		close(resultCh)
	}()

	// 总时间兜底，避免个别网络环境阻塞
	timer := time.NewTimer(12 * time.Second)
	defer timer.Stop()
	devices := []discoveredPrinter{}
	seen := map[string]bool{}
	for {
		select {
		case d, ok := <-resultCh:
			if !ok {
				return devices
			}
			if !seen[d.URI] {
				seen[d.URI] = true
				devices = append(devices, d)
			}
		case <-timer.C:
			return devices
		}
	}
}

func nextIP(ip net.IP) net.IP {
	out := append(net.IP(nil), ip...)
	for i := len(out) - 1; i >= 0; i-- {
		out[i]++
		if out[i] != 0 {
			break
		}
	}
	return out
}

func localIPv4Addresses() map[string]bool {
	result := map[string]bool{}
	ifaces, err := net.Interfaces()
	if err != nil {
		return result
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				if ip := n.IP.To4(); ip != nil {
					result[ip.String()] = true
				}
			}
		}
	}
	return result
}

func localPrivateNetworks() []*net.IPNet {
	result := []*net.IPNet{}
	ifaces, err := net.Interfaces()
	if err != nil {
		return result
	}
	seen := map[string]bool{}
	for _, iface := range ifaces {
		name := strings.ToLower(iface.Name)
		if iface.Flags&net.FlagUp == 0 || name == "lo" || strings.HasPrefix(name, "docker") ||
			strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "br-") || strings.HasPrefix(name, "virbr") {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := n.IP.To4()
			if ip == nil || !isPrivateIPv4(ip) {
				continue
			}
			mask := net.CIDRMask(24, 32)
			network := &net.IPNet{IP: ip.Mask(mask), Mask: mask}
			key := network.String()
			if !seen[key] {
				seen[key] = true
				result = append(result, network)
			}
		}
	}
	return result
}

func isPrivateIPv4(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	b := ip.To4()
	if b == nil {
		return false
	}
	if b[0] == 10 {
		return true
	}
	if b[0] == 172 && b[1] >= 16 && b[1] <= 31 {
		return true
	}
	if b[0] == 192 && b[1] == 168 {
		return true
	}
	return false
}
