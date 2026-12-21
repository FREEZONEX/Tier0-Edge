package appinstall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"backend/internal/appgateway"
	"backend/internal/repo"
	"github.com/google/uuid"
	"github.com/zeromicro/go-zero/core/logx"
)

func (s *Service) BindAccessGateway(g *appgateway.Gateway) { s.options.AccessGateway = g }

func (s *Service) initialAccess(appID string, c *DeploymentConfiguration) {
	c.AccessMode = "path"
	g := s.options.AccessGateway
	if g == nil || !g.NativeReady() {
		return
	}
	conf := g.NativeConfig()
	if conf.DefaultAccessMode == "port" && g.PortModeEnabled() && conf.ExternalHost != "" {
		c.AccessMode = "port"
	}
	if conf.DefaultAccessMode == "subdomain" && conf.SubdomainSuffix != "" {
		c.AccessMode = "subdomain"
		c.GeneratedDomains = true
		c.Domains = []string{strings.ReplaceAll(appID, "-", "") + "." + conf.SubdomainSuffix}
	}
}

func (s *Service) accessCapabilities() map[string]any {
	result := map[string]any{"enabled": false, "modes": []string{"path"}, "defaultMode": "path", "portRangeStart": 0, "portRangeEnd": 0, "domainSuffix": "", "externalHost": ""}
	g := s.options.AccessGateway
	if g == nil || !g.NativeReady() {
		result["reasonCode"] = "APP_GATEWAY_UNAVAILABLE"
		return result
	}
	conf := g.NativeConfig()
	modes := []string{"path", "subdomain"}
	portAvailable := g.PortModeEnabled() && conf.ExternalHost != ""
	if portAvailable {
		modes = append(modes, "port")
		result["portRangeStart"] = conf.PortRangeStart
		result["portRangeEnd"] = conf.PortRangeEnd
	}
	result["enabled"] = true
	result["modes"] = modes
	result["domainSuffix"] = conf.SubdomainSuffix
	result["externalHost"] = conf.ExternalHost
	if conf.DefaultAccessMode == "subdomain" || (conf.DefaultAccessMode == "port" && portAvailable) {
		result["defaultMode"] = conf.DefaultAccessMode
	}
	return result
}

func (s *Service) prepareAccess(ctx context.Context, appID string, c *DeploymentConfiguration) (*appgateway.NativeReservation, error) {
	if c.AccessMode == "" {
		c.AccessMode = "path"
	}
	if c.AccessMode == "path" && s.options.AccessGateway == nil {
		return nil, nil
	}
	g := s.options.AccessGateway
	if g == nil {
		return nil, invalidRequest("App gateway is unavailable")
	}
	if c.AccessMode == "port" {
		if !g.PortModeEnabled() {
			return nil, invalidRequest("dedicated port access mode is disabled in this deployment")
		}
		if g.NativeConfig().ExternalHost == "" {
			return nil, invalidRequest("App gateway public host is unavailable")
		}
	}
	if c.AccessMode == "subdomain" && len(c.Domains) == 0 {
		if g.NativeConfig().SubdomainSuffix == "" {
			return nil, invalidRequest("App domain is required")
		}
		c.Domains = []string{strings.ReplaceAll(appID, "-", "") + "." + g.NativeConfig().SubdomainSuffix}
		c.GeneratedDomains = true
		checked, err := normalizeConfiguration(c, c)
		if err != nil {
			return nil, err
		}
		c.Domains = checked.Domains
	}
	reservation, err := g.PrepareNative(ctx, appID, c.AccessMode, c.Port, c.Domains)
	if err != nil {
		return nil, invalidRequest(err.Error())
	}
	if c.AccessMode == "port" {
		c.Port = reservation.Port
	}
	return reservation, nil
}

func (s *Service) validateAccess(ctx context.Context, appID string, c *DeploymentConfiguration) error {
	candidate := *c
	reservation, err := s.prepareAccess(ctx, appID, &candidate)
	if err != nil {
		return err
	}
	if reservation != nil {
		reservation.Abort()
	}
	// Domain defaults are deterministic and can be persisted before admission.
	// Automatic ports remain zero until the installation owns its bound socket.
	c.Domains = candidate.Domains
	return nil
}

func (s *Service) configurationEntryURLs(appID string, c *DeploymentConfiguration, base string) ([]string, error) {
	path := "/apps/" + appID + "/"
	if c == nil || c.AccessMode == "" || c.AccessMode == "path" {
		if base != "" {
			return []string{strings.TrimRight(base, "/") + path}, nil
		}
		return []string{path}, nil
	}
	g := s.options.AccessGateway
	if g == nil || !g.NativeReady() {
		return nil, errors.New("App gateway is unavailable")
	}
	conf := g.NativeConfig()
	if c.AccessMode == "port" {
		if !g.PortModeEnabled() || c.Port <= 0 || conf.ExternalHost == "" {
			return nil, errors.New("App entry is unavailable")
		}
		host := conf.ExternalHost
		if parsed, err := url.Parse("http://" + host); err == nil && parsed.Hostname() != "" {
			host = parsed.Hostname()
		}
		return []string{conf.Scheme + "://" + net.JoinHostPort(host, strconv.Itoa(c.Port)) + "/"}, nil
	}
	urls := make([]string, 0, len(c.Domains))
	for _, domain := range c.Domains {
		authority := domain
		if conf.ExternalPort > 0 && !(conf.ExternalPort == 80 && conf.Scheme == "http") && !(conf.ExternalPort == 443 && conf.Scheme == "https") {
			authority = net.JoinHostPort(domain, strconv.Itoa(conf.ExternalPort))
		}
		urls = append(urls, conf.Scheme+"://"+authority+"/")
	}
	if len(urls) == 0 {
		return nil, errors.New("App entry is unavailable")
	}
	return urls, nil
}

// EntryURLs reads only the committed manifest. A request cannot choose a target
// address, App identity, candidate release, or arbitrary redirect origin.
func (s *Service) EntryURLs(ctx context.Context, appID, base string) ([]string, error) {
	if _, err := uuid.Parse(appID); err != nil {
		return nil, repo.ErrNotFound
	}
	if err := s.options.Validate(ctx, appID); err != nil {
		return nil, err
	}
	row, err := s.options.Repository.Get(ctx, appID)
	if err != nil {
		return nil, err
	}
	if row.ReleaseID == "" || row.Stage == "uninstalled" {
		return nil, repo.ErrNotFound
	}
	var bundle Bundle
	if err = json.Unmarshal(row.Manifest, &bundle); err != nil {
		return nil, fmt.Errorf("invalid saved App manifest")
	}
	if err = s.loadConfiguration(&bundle, appID); err != nil {
		return nil, err
	}
	return s.configurationEntryURLs(appID, bundle.Configuration, base)
}

// Only explicitly tracked generated domains follow a changed installation
// suffix. User-entered domains are never inferred from their spelling.
func (s *Service) reconcileGeneratedAccess(ctx context.Context, row repo.AppInstallation, suffix string) error {
	g := s.options.AccessGateway
	if g == nil || !g.NativeReady() {
		return nil
	}
	var bundle Bundle
	if err := json.Unmarshal(row.Manifest, &bundle); err != nil {
		return err
	}
	if err := s.loadConfiguration(&bundle, row.AppID); err != nil {
		return err
	}
	c := bundle.Configuration
	if c.AccessMode == "port" && !g.PortModeEnabled() {
		c.AccessMode = "path"
		c.Port = 0
		c.Domains = []string{}
		reservation, err := s.prepareAccess(ctx, row.AppID, c)
		if err != nil {
			return err
		}
		defer reservation.Abort()
		if bundle.ConfigurationRef != "" || len(s.options.ConfigurationKey) >= 24 {
			bundle.ConfigurationRef, err = s.saveConfiguration(row.AppID, c)
			if err != nil {
				return err
			}
		}
		manifest, err := json.Marshal(bundle)
		if err != nil {
			return err
		}
		if err = s.options.Repository.ReconcileNativeAccess(ctx, row.AppID, row.Revision, manifest, reservation.Routes); err != nil {
			return err
		}
		reservation.Publish()
		logx.Infof("[AppInstall] migrated App %s from disabled port access mode to path mode", row.AppID)
		return nil
	}
	if !c.GeneratedDomains || c.AccessMode != "subdomain" {
		return nil
	}
	if suffix == "" {
		return nil
	}
	domain := strings.ReplaceAll(row.AppID, "-", "") + "." + suffix
	if len(c.Domains) == 1 && c.Domains[0] == domain {
		return nil
	}
	c.Domains = []string{domain}
	reservation, err := s.prepareAccess(ctx, row.AppID, c)
	if err != nil {
		return err
	}
	defer reservation.Abort()
	bundle.ConfigurationRef, err = s.saveConfiguration(row.AppID, c)
	if err != nil {
		return err
	}
	manifest, err := json.Marshal(bundle)
	if err != nil {
		return err
	}
	if err = s.options.Repository.ReconcileNativeAccess(ctx, row.AppID, row.Revision, manifest, reservation.Routes); err != nil {
		return err
	}
	reservation.Publish()
	return nil
}
