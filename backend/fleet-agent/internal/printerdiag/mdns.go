package printerdiag

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"backend/fleet-agent/internal/hostnet"
)

var serviceTypes = []string{"_ipp._tcp.local.", "_ipps._tcp.local."}

type discoveryLink struct {
	iface   net.Interface
	localIP net.IP
	subnet  *net.IPNet
	source  net.IP
	policy  *hostnet.Policy
}

type browseResult struct {
	ads       []advertisement
	partial   bool
	available bool
}

type recordSet struct {
	link    discoveryLink
	records map[string]dnsmessage.Resource
	expires map[string]time.Time
}

// 链路必须支持组播；排除隧道、容器桥和软件回环，避免把覆盖网络当现场 LAN。
func physicalLink(iface net.Interface) bool {
	return iface.Flags&net.FlagMulticast != 0 && hostnet.PhysicalInterface(iface)
}

func discover(ctx context.Context) ([]advertisement, bool, bool) {
	policy, err := hostnet.NewPolicy(ctx)
	if err != nil {
		return nil, true, false
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, true, false
	}
	results := make(chan browseResult, 32)
	var workers sync.WaitGroup
	partial := false
	count := 0
	for _, iface := range ifaces {
		if !physicalLink(iface) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			partial = true
			continue
		}
		families := map[bool]bool{}
		for _, address := range addrs {
			ip, subnet, err := net.ParseCIDR(address.String())
			v4 := ip.To4() != nil
			if err != nil || !safeUnicast(ip) || families[v4] {
				continue
			}
			families[v4] = true
			if count >= cap(results) {
				partial = true
				continue
			}
			count++
			link := discoveryLink{iface: iface, localIP: ip, subnet: subnet, policy: policy}
			workers.Add(1)
			go func() { defer workers.Done(); results <- browse(ctx, link) }()
		}
	}
	workers.Wait()
	close(results)
	ads := map[string]advertisement{}
	available := false
	for result := range results {
		available = available || result.available
		partial = partial || result.partial
		for _, ad := range result.ads {
			ads[ad.printer.ID] = ad
		}
	}
	output := make([]advertisement, 0, len(ads))
	for _, ad := range ads {
		output = append(output, ad)
	}
	return output, partial, available
}

func queryPacket(name string, kind dnsmessage.Type) []byte {
	n, err := dnsmessage.NewName(name)
	if err != nil {
		return nil
	}
	message := dnsmessage.Message{Questions: []dnsmessage.Question{{Name: n, Type: kind, Class: dnsmessage.ClassINET}}}
	packet, _ := message.Pack()
	return packet
}

func browse(ctx context.Context, link discoveryLink) browseResult {
	result := browseResult{}
	network, group := "udp4", &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	if link.localIP.To4() == nil {
		network = "udp6"
		group = &net.UDPAddr{IP: net.ParseIP("ff02::fb"), Port: 5353, Zone: link.iface.Name}
	}
	conn, err := net.ListenMulticastUDP(network, &link.iface, group)
	if err != nil {
		result.partial = true
		return result
	}
	defer conn.Close()
	readPacket, err := multicastReader(conn, link.iface, network)
	if err != nil {
		result.partial = true
		return result
	}
	result.available = true
	queries := map[string]bool{}
	send := func(name string, kind dnsmessage.Type) {
		key := name + "/" + kind.String()
		if queries[key] {
			return
		}
		if len(queries) >= 258 {
			result.partial = true
			return
		}
		queries[key] = true
		if _, err := conn.WriteToUDP(queryPacket(name, kind), group); err != nil {
			result.partial = true
		}
	}
	for _, service := range serviceTypes {
		send(service, dnsmessage.TypePTR)
	}
	nextQuery := time.Now().Add(time.Second)
	sources := map[string]*recordSet{}
	buffer := make([]byte, 9000)
	for ctx.Err() == nil {
		if conn.SetReadDeadline(time.Now().Add(100*time.Millisecond)) != nil {
			result.partial = true
			break
		}
		n, address, ttl, index, err := readPacket(buffer)
		if err != nil {
			if neterr, ok := err.(net.Error); ok && neterr.Timeout() {
				if time.Now().After(nextQuery) {
					for _, service := range serviceTypes {
						if _, err := conn.WriteToUDP(queryPacket(service, dnsmessage.TypePTR), group); err != nil {
							result.partial = true
						}
					}
					nextQuery = time.Now().Add(time.Second)
				}
				continue
			}
			result.partial = true
			break
		}
		source, ok := address.(*net.UDPAddr)
		if !ok || source.Port != 5353 || ttl != 255 || index != link.iface.Index || !safeUnicast(source.IP) || !allowedSource(link.policy, source.IP) {
			continue
		}
		sourceLink, onLink := linkForSource(link, source.IP)
		if !onLink {
			continue
		}
		var message dnsmessage.Message
		if message.Unpack(buffer[:n]) != nil || !message.Header.Response || message.Header.RCode != dnsmessage.RCodeSuccess {
			continue
		}
		if n == len(buffer) || message.Header.Truncated {
			result.partial = true
		}
		key := source.IP.String()
		set := sources[key]
		if set == nil {
			if len(sources) >= maxPrinters {
				result.partial = true
				continue
			}
			copyLink := sourceLink
			copyLink.source = source.IP
			set = &recordSet{link: copyLink, records: map[string]dnsmessage.Resource{}, expires: map[string]time.Time{}}
			sources[key] = set
		}
		for _, resource := range append(message.Answers, message.Additionals...) {
			if uint16(resource.Header.Class)&0x7fff != uint16(dnsmessage.ClassINET) {
				continue
			}
			name := strings.ToLower(resource.Header.Name.String())
			// 只保留本次打印发现所需记录，不缓存无关 mDNS 资产或完整 TXT 广告。
			switch body := resource.Body.(type) {
			case *dnsmessage.PTRResource:
				if !validInstance(body.PTR.String(), name) {
					if name == serviceTypes[0] || name == serviceTypes[1] {
						result.partial = true
					}
					continue
				}
			case *dnsmessage.SRVResource:
				if !printerInstance(name) {
					continue
				}
				if !safeHost(body.Target.String()) {
					result.partial = true
					continue
				}
			case *dnsmessage.TXTResource:
				if !printerInstance(name) {
					continue
				}
				fields := []string{}
				for _, field := range body.TXT {
					if len(field) >= 3 && strings.EqualFold(field[:3], "rp=") {
						fields = append(fields, field)
						if len(fields) == 2 {
							break
						}
					}
				}
				resource.Body = &dnsmessage.TXTResource{TXT: fields}
			case *dnsmessage.AResource:
				if !safeHost(name) || !net.IP(body.A[:]).Equal(source.IP) {
					continue
				}
			case *dnsmessage.AAAAResource:
				if !safeHost(name) || !net.IP(body.AAAA[:]).Equal(source.IP) {
					continue
				}
			default:
				continue
			}
			resourceKey := name + "/" + resource.Header.Type.String()
			if ptr, ok := resource.Body.(*dnsmessage.PTRResource); ok {
				resourceKey += "/" + strings.ToLower(ptr.PTR.String())
			}
			if resource.Header.TTL == 0 {
				delete(set.records, resourceKey)
				continue
			}
			if len(set.records) >= 512 {
				result.partial = true
				continue
			}
			set.records[resourceKey] = resource
			set.expires[resourceKey] = time.Now().Add(time.Duration(resource.Header.TTL) * time.Second)
			switch body := resource.Body.(type) {
			case *dnsmessage.PTRResource:
				if validInstance(body.PTR.String(), name) {
					send(body.PTR.String(), dnsmessage.TypeSRV)
					send(body.PTR.String(), dnsmessage.TypeTXT)
				}
			case *dnsmessage.SRVResource:
				if printerInstance(name) && safeHost(body.Target.String()) {
					send(body.Target.String(), dnsmessage.TypeA)
					send(body.Target.String(), dnsmessage.TypeAAAA)
				}
			}
		}
	}
	for _, set := range sources {
		ads, incomplete := set.advertisements()
		result.ads = append(result.ads, ads...)
		result.partial = result.partial || incomplete
	}
	return result
}

type packetReader func([]byte) (int, net.Addr, int, int, error)

func linkForSource(link discoveryLink, ip net.IP) (discoveryLink, bool) {
	addresses, err := link.iface.Addrs()
	if err != nil {
		return discoveryLink{}, false
	}
	for _, address := range addresses {
		local, subnet, err := net.ParseCIDR(address.String())
		if err == nil && (local.To4() != nil) == (ip.To4() != nil) && safeUnicast(local) && subnet.Contains(ip) {
			link.localIP = local
			link.subnet = subnet
			return link, true
		}
	}
	return discoveryLink{}, false
}

func allowedSource(policy *hostnet.Policy, ip net.IP) bool {
	address, ok := netip.AddrFromSlice(ip)
	return ok && (policy.Allows(address.Unmap()) || policy.AllowsDiscoveredLinkLocal(address.Unmap()))
}

func validInstance(instance, service string) bool {
	for _, allowed := range serviceTypes {
		if service == allowed && strings.HasSuffix(strings.ToLower(instance), "."+allowed) {
			name := instance[:len(instance)-len(allowed)-1]
			return safeText(name, 63)
		}
	}
	return false
}

func printerInstance(name string) bool {
	for _, service := range serviceTypes {
		if validInstance(name, service) {
			return true
		}
	}
	return false
}

func (set *recordSet) advertisements() ([]advertisement, bool) {
	ads := []advertisement{}
	partial := false
	for key, expires := range set.expires {
		if !expires.After(time.Now()) {
			delete(set.records, key)
		}
	}
	for _, service := range serviceTypes {
		for ptrKey, ptrResource := range set.records {
			ptr, ok := ptrResource.Body.(*dnsmessage.PTRResource)
			if !ok || !strings.EqualFold(ptrResource.Header.Name.String(), service) {
				continue
			}
			instance := ptr.PTR.String()
			if !validInstance(instance, service) {
				partial = true
				continue
			}
			srvKey := strings.ToLower(instance) + "/" + dnsmessage.TypeSRV.String()
			srvResource, ok := set.records[srvKey]
			srv, srvOK := srvResource.Body.(*dnsmessage.SRVResource)
			if !ok || !srvOK {
				partial = true
				continue
			}
			txtKey := strings.ToLower(instance) + "/" + dnsmessage.TypeTXT.String()
			txtResource, ok := set.records[txtKey]
			txt, txtOK := txtResource.Body.(*dnsmessage.TXTResource)
			if !ok || !txtOK {
				partial = true
				continue
			}
			rp := ""
			for _, field := range txt.TXT {
				if len(field) > 3 && strings.EqualFold(field[:3], "rp=") {
					if rp != "" {
						rp = ""
						break
					}
					rp = field[3:]
				}
			}
			found := false
			for addressKey, addressResource := range set.records {
				if !strings.EqualFold(addressResource.Header.Name.String(), srv.Target.String()) {
					continue
				}
				var ip net.IP
				switch body := addressResource.Body.(type) {
				case *dnsmessage.AResource:
					ip = net.IP(body.A[:])
				case *dnsmessage.AAAAResource:
					ip = net.IP(body.AAAA[:])
				default:
					continue
				}
				ttl := min(ptrResource.Header.TTL, srvResource.Header.TTL, txtResource.Header.TTL, addressResource.Header.TTL)
				ad, valid := makeAdvertisement(instance, service, srv.Target.String(), srv.Port, rp, ip, set.link, ttl)
				if valid {
					ad.expires = minTime(ad.expires, set.expires[ptrKey], set.expires[srvKey], set.expires[txtKey], set.expires[addressKey])
					ads = append(ads, ad)
					found = true
				}
			}
			if !found {
				partial = true
			}
		}
	}
	return ads, partial
}

func minTime(values ...time.Time) time.Time {
	result := values[0]
	for _, value := range values[1:] {
		if value.Before(result) {
			result = value
		}
	}
	return result
}
