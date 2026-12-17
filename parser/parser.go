package parser

import (
	"bufio"
	"bytes"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/czerwonk/bird_exporter/protocol"
)

const maxProtocolLineBytes = 1 << 20

var (
	protocolRegex    *regexp.Regexp
	descriptionRegex *regexp.Regexp
	routeRegex       *regexp.Regexp
	uptimeRegex      *regexp.Regexp
	routeChangeRegex *regexp.Regexp
	filterRegex      *regexp.Regexp
	channelRegex     *regexp.Regexp
	anyChannelRegex  *regexp.Regexp
)

type context struct {
	current   *protocol.Protocol
	line      string
	handled   bool
	protocols []*protocol.Protocol
	ipVersion string
	// set while inside a channel without metrics (vpn6-mpls, flow6, ...), whose lines would land in the previous channel
	inUnknownChannel bool
}

func init() {
	protocolRegex = regexp.MustCompile(`^(?:1002\-)?([^\s]+)\s+(MRT|BGP|BFD|OSPF|RPKI|RIP|RAdv|Pipe|Perf|Direct|Babel|Device|Kernel|Static)\s+([^\s]+)\s+([^\s]+)\s+(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:|\.\d+)|[^\s]+)(?:\s+(.*?))?$`)
	descriptionRegex = regexp.MustCompile(`Description:\s+(.*)`)
	routeRegex = regexp.MustCompile(`^\s+Routes:\s+(\d+) imported, (?:(\d+) filtered, )?(\d+) exported(?:, (\d+) preferred)?`)
	uptimeRegex = regexp.MustCompile(`^(?:((\d+):(\d{2}):(\d{2})(?:\.\d+)?)|(\d+)|(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?))$`)
	routeChangeRegex = regexp.MustCompile(`(Import|Export) (updates|withdraws):\s+(\d+|---)\s+(\d+|---)\s+(\d+|---)\s+(\d+|---)\s+(\d+|---)(?:\s+(\d+|---)\s+(\d+|---))?`)
	filterRegex = regexp.MustCompile(`(Input|Output) filter:\s+(.*)`)
	channelRegex = regexp.MustCompile(`^(?:100[26]-)?\s+Channel (?:ipv|roa)(4|6)(?:\s|$)`)
	anyChannelRegex = regexp.MustCompile(`^(?:100[26]-)?\s+Channel \S+$`)
}

// ParseProtocols parses bird output and returns protocol.Protocol structs
func ParseProtocols(data []byte, ipVersion string) []*protocol.Protocol {
	protocols, _ := ParseProtocolsWithError(data, ipVersion)
	return protocols
}

// ParseProtocolsWithError parses BIRD output and reports scanner failures.
func ParseProtocolsWithError(data []byte, ipVersion string) ([]*protocol.Protocol, error) {
	reader := bytes.NewReader(data)
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), maxProtocolLineBytes)

	c := &context{protocols: make([]*protocol.Protocol, 0), ipVersion: ipVersion}

	var handlers = []func(*context){
		handleEmptyLine,
		parseLineForProtocol,
		parseLineForDescription,
		parseLineForChannel,
		skipUnknownChannelLine,
		parseLineForRoutes,
		parseLineForRouteChanges,
		parseLineForFilterName,
	}

	for scanner.Scan() {
		c.line = strings.TrimRight(scanner.Text(), " ")
		c.handled = false

		for _, h := range handlers {
			if !c.handled {
				h(c)
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return c.protocols, fmt.Errorf("scan BIRD protocols reply: %w", err)
	}

	return c.protocols, nil
}

func handleEmptyLine(c *context) {
	if c.line != "" {
		return
	}

	c.current = nil
	c.inUnknownChannel = false
	c.handled = true
}

func parseLineForProtocol(c *context) {
	match := protocolRegex.FindStringSubmatch(c.line)

	if match == nil {
		return
	}
	proto := parseProto(match[2])
	ut := parseUptime(match[5])

	c.current = protocol.NewProtocol(match[1], proto, c.ipVersion, ut)
	c.current.Up = parseState(match[4])
	c.current.State = match[6]

	c.protocols = append(c.protocols, c.current)
	c.inUnknownChannel = false
	c.handled = true
}

func parseLineForDescription(c *context) {
	if c.current == nil {
		return
	}

	match := descriptionRegex.FindStringSubmatch(c.line)

	if match == nil {
		return
	}

	if len(match) <= 1 {
		return
	}

	c.current.Description = strings.Join(match[1:], " ")
}

func parseProto(val string) protocol.Proto {
	switch val {
	case "BGP":
		return protocol.BGP
	case "OSPF":
		return protocol.OSPF
	case "Direct":
		return protocol.Direct
	case "Kernel":
		return protocol.Kernel
	case "Static":
		return protocol.Static
	case "Babel":
		return protocol.Babel
	case "RPKI":
		return protocol.RPKI
	case "BFD":
		return protocol.BFD
	}

	return protocol.PROTO_UNKNOWN
}

func parseState(state string) int {
	if state == "up" {
		return 1
	}

	return 0
}

func parseUptime(value string) int {
	match := uptimeRegex.FindStringSubmatch(value)

	if match == nil {
		return 0
	}

	if len(match[1]) > 0 {
		return parseUptimeForDuration(match)
	}

	if len(match[5]) > 0 {
		return parseUptimeForTimestamp(value)
	}

	return parseUptimeForIso(value)
}

func parseLineForChannel(c *context) {
	if c.ipVersion != "" || c.current == nil {
		return
	}

	channel := channelRegex.FindStringSubmatch(c.line)
	if channel == nil {
		// Before a known channel there is no series to overwrite, and a protocol of unknown channels only keeps its counts.
		if c.current.IPVersion != "" && anyChannelRegex.MatchString(c.line) {
			c.inUnknownChannel = true
			c.handled = true
		}
		return
	}
	c.inUnknownChannel = false

	if len(c.current.IPVersion) == 0 {
		// The lines of an unknown channel before this one went into the protocol; none of them are this channel's.
		*c.current = *channelOf(c.current, channel[1])
	} else {
		c.current = channelOf(c.current, channel[1])
		c.protocols = append(c.protocols, c.current)
	}

	c.handled = true
}

// channelOf starts the series of one of p's channels with p's protocol attributes alone.
func channelOf(p *protocol.Protocol, ipVersion string) *protocol.Protocol {
	return &protocol.Protocol{
		Name:        p.Name,
		Description: p.Description,
		Proto:       p.Proto,
		Up:          p.Up,
		State:       p.State,
		Uptime:      p.Uptime,
		IPVersion:   ipVersion,
	}
}

func skipUnknownChannelLine(c *context) {
	c.handled = c.inUnknownChannel
}

func parseLineForRoutes(c *context) {
	if c.current == nil {
		return
	}

	match := routeRegex.FindStringSubmatch(c.line)
	if match == nil {
		return
	}

	c.current.Imported, _ = strconv.ParseInt(match[1], 10, 64)
	c.current.Exported, _ = strconv.ParseInt(match[3], 10, 64)

	if len(match[2]) > 0 {
		c.current.Filtered, _ = strconv.ParseInt(match[2], 10, 64)
	}

	if len(match[4]) > 0 {
		c.current.Preferred, _ = strconv.ParseInt(match[4], 10, 64)
	}

	c.handled = true
}

func parseLineForRouteChanges(c *context) {
	if c.current == nil {
		return
	}

	match := routeChangeRegex.FindStringSubmatch(c.line)
	if match == nil {
		return
	}
	c.handled = true

	x := getRouteChangeCount(match, c.current)
	x.Received = parseRouteChangeValue(match[3])
	x.Rejected = parseRouteChangeValue(match[4])
	x.Filtered = parseRouteChangeValue(match[5])
	x.Ignored = parseRouteChangeValue(match[6])

	if len(match[8]) > 0 { // v3 format
		x.RxLimit = parseRouteChangeValue(match[7])
		x.Limit = parseRouteChangeValue(match[8])
		x.Accepted = parseRouteChangeValue(match[9])
		c.current.RouteChangeFormatV3 = true
	} else {
		x.Accepted = parseRouteChangeValue(match[7])
	}
}

func getRouteChangeCount(values []string, p *protocol.Protocol) *protocol.RouteChangeCount {
	if values[1] == "Import" {
		if values[2] == "updates" {
			return &p.ImportUpdates
		}

		return &p.ImportWithdraws
	}

	if values[2] == "updates" {
		return &p.ExportUpdates
	}

	return &p.ExportWithdraws
}

func parseRouteChangeValue(value string) int64 {
	if value == "---" {
		return 0
	}

	return parseInt(value)
}

func parseLineForFilterName(c *context) {
	if c.current == nil {
		return
	}

	match := filterRegex.FindStringSubmatch(c.line)
	if match == nil {
		return
	}

	if match[1] == "Input" {
		c.current.ImportFilter = match[2]
	} else {
		c.current.ExportFilter = match[2]
	}

	c.handled = true
}
