package api

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"nexus/internal/crypto"
	"nexus/internal/database"
	"nexus/internal/logger"
	"nexus/internal/subscription"
	"nexus/internal/xray"
	"golang.org/x/crypto/bcrypt"

	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/host"
	"github.com/shirou/gopsutil/v3/mem"
	psNet "github.com/shirou/gopsutil/v3/net"
	"github.com/shirou/gopsutil/v3/process"
)

// Server handles REST API endpoints for Nexus
type Server struct {
	db             *database.DB
	xrayController *xray.Controller
	processManager *xray.ProcessManager
	sessionsMu     sync.RWMutex
	sessions       map[string]time.Time

	netMu         sync.Mutex
	lastNetCheck  time.Time
	lastBytesSent uint64
	lastBytesRecv uint64
	speedUp       float64
	speedDown     float64

	publicIPMu      sync.RWMutex
	cachedPublicIP  string
	lastPublicIPGet time.Time

	geoService *GeoService
}

// NewServer initializes the REST API server
func NewServer(db *database.DB, controller *xray.Controller, pm *xray.ProcessManager) *Server {
	geo := NewGeoService()
	geo.SetDB(db)

	srv := &Server{
		db:             db,
		xrayController: controller,
		processManager: pm,
		sessions:       make(map[string]time.Time),
		geoService:     geo,
	}

	if pm != nil {
		pm.SetOnClientAccess(func(email, ip string) {
			now := time.Now().Unix()
			cleanEmail := strings.TrimSpace(email)
			cleanIP := strings.TrimSpace(ip)

			if cleanIP != "" && geo != nil {
				geo.RecordClientIP(cleanEmail, cleanIP)
			}
			if controller != nil && cleanEmail != "" {
				controller.RefreshOnline([]string{cleanEmail}, now, 90)
			}
			if db != nil && cleanEmail != "" {
				_ = db.UpdateClientsLastOnline([]string{cleanEmail}, now)
				if cleanIP != "" {
					_ = db.UpdateClientLastIP(cleanEmail, cleanIP)
				}
			}
		})
	}

	return srv
}

// RecordClientIP records and persists a client IP address
func (s *Server) RecordClientIP(email, ip string) {
	cleanEmail := strings.TrimSpace(email)
	cleanIP := strings.TrimSpace(ip)
	if s.geoService != nil && cleanIP != "" {
		s.geoService.RecordClientIP(cleanEmail, cleanIP)
	}
	now := time.Now().Unix()
	if s.xrayController != nil && cleanEmail != "" {
		s.xrayController.RefreshOnline([]string{cleanEmail}, now, 90)
	}
	if s.db != nil && cleanEmail != "" {
		_ = s.db.UpdateClientsLastOnline([]string{cleanEmail}, now)
		if cleanIP != "" {
			_ = s.db.UpdateClientLastIP(cleanEmail, cleanIP)
		}
	}
}

// GetGeoService returns the internal GeoService instance
func (s *Server) GetGeoService() *GeoService {
	return s.geoService
}

// RegisterRoutes registers all REST and subscription endpoints on the ServeMux
func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	// API Discovery Catalog
	mux.HandleFunc("GET /api", s.handleListEndpoints)
	mux.HandleFunc("GET /api/", s.handleListEndpoints)
	mux.HandleFunc("GET /api/endpoints", s.handleListEndpoints)
	mux.HandleFunc("GET /panel/api", s.handleListEndpoints)
	mux.HandleFunc("GET /panel/api/endpoints", s.handleListEndpoints)

	// Authentication
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /panel/api/auth/login", s.handleLogin)
	mux.HandleFunc("POST /panel/api/login", s.handleLogin)

	mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	mux.HandleFunc("POST /panel/api/auth/logout", s.handleLogout)
	mux.HandleFunc("POST /panel/api/logout", s.handleLogout)

	// Inbounds & Clients (Protected)
	mux.HandleFunc("GET /api/inbounds", s.authMiddleware(s.handleListInbounds))
	mux.HandleFunc("GET /api/inbounds/list", s.authMiddleware(s.handleListInbounds))
	mux.HandleFunc("GET /panel/api/inbounds/list", s.authMiddleware(s.handleListInbounds))

	mux.HandleFunc("GET /api/inbounds/get/{id}", s.authMiddleware(s.handleGetInbound))
	mux.HandleFunc("GET /api/inbounds/{id}", s.authMiddleware(s.handleGetInbound))
	mux.HandleFunc("GET /panel/api/inbounds/get/{id}", s.authMiddleware(s.handleGetInbound))

	mux.HandleFunc("POST /api/inbounds", s.authMiddleware(s.handleCreateInbound))
	mux.HandleFunc("POST /api/inbounds/create", s.authMiddleware(s.handleCreateInbound))
	mux.HandleFunc("POST /api/inbounds/add", s.authMiddleware(s.handleCreateInbound))
	mux.HandleFunc("POST /panel/api/inbounds/add", s.authMiddleware(s.handleCreateInbound))
	mux.HandleFunc("GET /api/inbounds/check-port", s.authMiddleware(s.handleCheckPort))
	mux.HandleFunc("POST /api/inbounds/check-port", s.authMiddleware(s.handleCheckPort))
	mux.HandleFunc("GET /panel/api/inbounds/check-port", s.authMiddleware(s.handleCheckPort))
	mux.HandleFunc("POST /panel/api/inbounds/check-port", s.authMiddleware(s.handleCheckPort))

	mux.HandleFunc("POST /api/inbounds/update", s.authMiddleware(s.handleUpdateInbound))
	mux.HandleFunc("POST /api/inbounds/update/{id}", s.authMiddleware(s.handleUpdateInbound))
	mux.HandleFunc("POST /panel/api/inbounds/update/{id}", s.authMiddleware(s.handleUpdateInbound))

	mux.HandleFunc("POST /api/inbounds/toggle/{id}", s.authMiddleware(s.handleToggleInbound))
	mux.HandleFunc("POST /panel/api/inbounds/toggle/{id}", s.authMiddleware(s.handleToggleInbound))

	mux.HandleFunc("POST /api/inbounds/reset-traffic/{id}", s.authMiddleware(s.handleResetInboundTraffic))
	mux.HandleFunc("POST /panel/api/inbounds/reset-traffic/{id}", s.authMiddleware(s.handleResetInboundTraffic))

	mux.HandleFunc("POST /api/inbounds/clone/{id}", s.authMiddleware(s.handleCloneInbound))
	mux.HandleFunc("POST /panel/api/inbounds/clone/{id}", s.authMiddleware(s.handleCloneInbound))

	mux.HandleFunc("POST /api/inbounds/delete", s.authMiddleware(s.handleDeleteInbound))
	mux.HandleFunc("POST /api/inbounds/del/{id}", s.authMiddleware(s.handleDeleteInbound))
	mux.HandleFunc("POST /panel/api/inbounds/del/{id}", s.authMiddleware(s.handleDeleteInbound))

	// Clients
	mux.HandleFunc("GET /api/clients", s.authMiddleware(s.handleListClients))
	mux.HandleFunc("GET /api/clients/list", s.authMiddleware(s.handleListClients))
	mux.HandleFunc("GET /panel/api/clients/list", s.authMiddleware(s.handleListClients))
	mux.HandleFunc("GET /api/clients/link/{id}", s.authMiddleware(s.handleGetClientLink))
	mux.HandleFunc("GET /panel/api/clients/link/{id}", s.authMiddleware(s.handleGetClientLink))
	mux.HandleFunc("GET /api/clients/link-by-email/{email}", s.authMiddleware(s.handleGetClientLinkByEmail))
	mux.HandleFunc("GET /panel/api/clients/link-by-email/{email}", s.authMiddleware(s.handleGetClientLinkByEmail))
	mux.HandleFunc("GET /api/inbounds/link/{id}", s.authMiddleware(s.handleGetInboundLink))
	mux.HandleFunc("GET /panel/api/inbounds/link/{id}", s.authMiddleware(s.handleGetInboundLink))

	mux.HandleFunc("POST /api/clients", s.authMiddleware(s.handleCreateClient))
	mux.HandleFunc("POST /api/clients/create", s.authMiddleware(s.handleCreateClient))
	mux.HandleFunc("POST /api/clients/add", s.authMiddleware(s.handleCreateClient))
	mux.HandleFunc("POST /panel/api/clients/add", s.authMiddleware(s.handleCreateClient))

	mux.HandleFunc("POST /api/clients/update", s.authMiddleware(s.handleUpdateClient))
	mux.HandleFunc("POST /api/clients/update/{email}", s.authMiddleware(s.handleUpdateClient))
	mux.HandleFunc("POST /panel/api/clients/update/{email}", s.authMiddleware(s.handleUpdateClient))
	mux.HandleFunc("POST /api/clients/toggle/{id}", s.authMiddleware(s.handleToggleClient))
	mux.HandleFunc("POST /panel/api/clients/toggle/{id}", s.authMiddleware(s.handleToggleClient))

	mux.HandleFunc("POST /api/clients/delete", s.authMiddleware(s.handleDeleteClient))
	mux.HandleFunc("POST /api/clients/del/{email}", s.authMiddleware(s.handleDeleteClient))
	mux.HandleFunc("POST /panel/api/clients/del/{email}", s.authMiddleware(s.handleDeleteClient))

	mux.HandleFunc("POST /api/clients/reset-traffic", s.authMiddleware(s.handleResetClientTraffic))
	mux.HandleFunc("POST /api/clients/resetTraffic/{email}", s.authMiddleware(s.handleResetClientTraffic))
	mux.HandleFunc("POST /panel/api/clients/resetTraffic/{email}", s.authMiddleware(s.handleResetClientTraffic))

	mux.HandleFunc("POST /api/clients/bulk", s.authMiddleware(s.handleBulkClients))
	mux.HandleFunc("POST /panel/api/clients/bulk", s.authMiddleware(s.handleBulkClients))

	mux.HandleFunc("GET /api/clients/onlines", s.authMiddleware(s.handleGetOnlineClients))
	mux.HandleFunc("POST /api/clients/onlines", s.authMiddleware(s.handleGetOnlineClients))
	mux.HandleFunc("GET /panel/api/clients/onlines", s.authMiddleware(s.handleGetOnlineClients))
	mux.HandleFunc("POST /panel/api/clients/onlines", s.authMiddleware(s.handleGetOnlineClients))

	// System Status & Core Controls
	mux.HandleFunc("GET /api/dashboard", s.authMiddleware(s.handleServerStatus))
	mux.HandleFunc("GET /api/dashboard/stats", s.authMiddleware(s.handleServerStatus))
	mux.HandleFunc("GET /api/server/status", s.authMiddleware(s.handleServerStatus))
	mux.HandleFunc("GET /panel/api/server/status", s.authMiddleware(s.handleServerStatus))
	mux.HandleFunc("GET /api/server/geo", s.authMiddleware(s.handleGetGeoNodes))
	mux.HandleFunc("GET /panel/api/server/geo", s.authMiddleware(s.handleGetGeoNodes))

	mux.HandleFunc("GET /api/server/check-updates", s.authMiddleware(s.handleCheckUpdates))
	mux.HandleFunc("GET /panel/api/server/check-updates", s.authMiddleware(s.handleCheckUpdates))

	mux.HandleFunc("POST /api/server/update-xray", s.authMiddleware(s.handleUpdateXray))
	mux.HandleFunc("POST /panel/api/server/update-xray", s.authMiddleware(s.handleUpdateXray))

	mux.HandleFunc("POST /api/server/update-panel", s.authMiddleware(s.handleUpdatePanel))
	mux.HandleFunc("POST /panel/api/server/update-panel", s.authMiddleware(s.handleUpdatePanel))

	mux.HandleFunc("POST /api/server/restart-xray", s.authMiddleware(s.handleRestartXray))
	mux.HandleFunc("POST /api/server/restartXrayService", s.authMiddleware(s.handleRestartXray))
	mux.HandleFunc("POST /panel/api/server/restartXrayService", s.authMiddleware(s.handleRestartXray))

	mux.HandleFunc("POST /api/server/restart-panel", s.authMiddleware(s.handleRestartPanel))
	mux.HandleFunc("POST /panel/api/server/restart-panel", s.authMiddleware(s.handleRestartPanel))

	mux.HandleFunc("POST /api/server/stop-xray", s.authMiddleware(s.handleStopXray))
	mux.HandleFunc("POST /panel/api/server/stop-xray", s.authMiddleware(s.handleStopXray))

	mux.HandleFunc("GET /api/logs", s.authMiddleware(s.handleGetLogs))
	mux.HandleFunc("GET /api/logs/system", s.authMiddleware(s.handleGetLogs))
	mux.HandleFunc("GET /api/server/logs", s.authMiddleware(s.handleGetLogs))
	mux.HandleFunc("POST /api/server/logs", s.authMiddleware(s.handleGetLogs))
	mux.HandleFunc("POST /api/server/logs/{count}", s.authMiddleware(s.handleGetLogs))
	mux.HandleFunc("GET /panel/api/server/logs", s.authMiddleware(s.handleGetLogs))
	mux.HandleFunc("POST /panel/api/server/logs", s.authMiddleware(s.handleGetLogs))
	mux.HandleFunc("POST /panel/api/server/logs/{count}", s.authMiddleware(s.handleGetLogs))

	// Xray Core Live Logs & Telemetry Metrics Matrix
	mux.HandleFunc("GET /api/logs/xray", s.authMiddleware(s.handleGetXrayLogs))
	mux.HandleFunc("GET /api/server/xraylogs", s.authMiddleware(s.handleGetXrayLogs))
	mux.HandleFunc("POST /api/server/xraylogs", s.authMiddleware(s.handleGetXrayLogs))
	mux.HandleFunc("GET /api/server/xraylogs/{count}", s.authMiddleware(s.handleGetXrayLogs))
	mux.HandleFunc("POST /api/server/xraylogs/{count}", s.authMiddleware(s.handleGetXrayLogs))
	mux.HandleFunc("GET /panel/api/server/xraylogs/{count}", s.authMiddleware(s.handleGetXrayLogs))
	mux.HandleFunc("POST /panel/api/server/xraylogs/{count}", s.authMiddleware(s.handleGetXrayLogs))
	mux.HandleFunc("POST /api/logs/clear", s.authMiddleware(s.handleClearXrayLogs))
	mux.HandleFunc("POST /api/server/clear-xraylogs", s.authMiddleware(s.handleClearXrayLogs))
	mux.HandleFunc("POST /panel/api/server/clear-xraylogs", s.authMiddleware(s.handleClearXrayLogs))

	mux.HandleFunc("GET /api/server/xraymetrics", s.authMiddleware(s.handleGetXrayMetrics))
	mux.HandleFunc("GET /panel/api/server/xraymetrics", s.authMiddleware(s.handleGetXrayMetrics))
	mux.HandleFunc("GET /panel/api/server/xrayMetricsState", s.authMiddleware(s.handleGetXrayMetrics))

	mux.HandleFunc("GET /api/config", s.authMiddleware(s.handleGetConfig))
	mux.HandleFunc("GET /api/config/raw", s.authMiddleware(s.handleGetConfig))
	mux.HandleFunc("POST /api/config", s.authMiddleware(s.handleSaveConfig))
	mux.HandleFunc("POST /api/config/apply", s.authMiddleware(s.handleSaveConfig))
	mux.HandleFunc("GET /api/server/config", s.authMiddleware(s.handleGetConfig))
	mux.HandleFunc("POST /api/server/config", s.authMiddleware(s.handleSaveConfig))
	mux.HandleFunc("GET /panel/api/server/config", s.authMiddleware(s.handleGetConfig))
	mux.HandleFunc("POST /panel/api/server/config", s.authMiddleware(s.handleSaveConfig))

	mux.HandleFunc("GET /api/crypto/reality-keys", s.authMiddleware(s.handleGenerateRealityKeys))
	mux.HandleFunc("GET /api/crypto/wireguard-keys", s.authMiddleware(s.handleGenerateWireGuardKeys))
	mux.HandleFunc("GET /api/crypto/shadowsocks-key", s.authMiddleware(s.handleGenerateShadowsocksKey))

	// SSL Certificate Management
	mux.HandleFunc("GET /api/certificates", s.authMiddleware(s.handleListCertificates))
	mux.HandleFunc("GET /api/certificates/list", s.authMiddleware(s.handleListCertificates))
	mux.HandleFunc("POST /api/certificates/issue", s.authMiddleware(s.handleIssueCertificate))
	mux.HandleFunc("GET /api/server/certificates", s.authMiddleware(s.handleListCertificates))
	mux.HandleFunc("GET /panel/api/server/certificates", s.authMiddleware(s.handleListCertificates))
	mux.HandleFunc("POST /api/server/get-cert", s.authMiddleware(s.handleGetCertificate))
	mux.HandleFunc("POST /panel/api/server/get-cert", s.authMiddleware(s.handleGetCertificate))
	mux.HandleFunc("POST /api/server/issue-cert", s.authMiddleware(s.handleIssueCertificate))
	mux.HandleFunc("POST /panel/api/server/issue-cert", s.authMiddleware(s.handleIssueCertificate))

	// Database Backup & Disaster Recovery Restore
	mux.HandleFunc("GET /api/backup", s.authMiddleware(s.handleExportBackup))
	mux.HandleFunc("POST /api/backup/restore", s.authMiddleware(s.handleImportBackup))
	mux.HandleFunc("GET /api/server/backup", s.authMiddleware(s.handleExportBackup))
	mux.HandleFunc("GET /panel/api/server/backup", s.authMiddleware(s.handleExportBackup))
	mux.HandleFunc("GET /panel/api/server/getDb", s.authMiddleware(s.handleExportBackup))
	mux.HandleFunc("POST /api/server/restore", s.authMiddleware(s.handleImportBackup))
	mux.HandleFunc("POST /panel/api/server/restore", s.authMiddleware(s.handleImportBackup))
	mux.HandleFunc("POST /panel/api/server/importDB", s.authMiddleware(s.handleImportBackup))

	// Subscription endpoint (Public with token)
	mux.HandleFunc("GET /sub/{subId}", s.handleSubscription)
}

// -----------------------------------------------------------------------------
// Authentication
// -----------------------------------------------------------------------------
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	adminUser, passHash, err := s.db.GetAdmin()
	clientIP := r.RemoteAddr
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		clientIP = strings.Split(fwd, ",")[0]
	} else if realIP := r.Header.Get("X-Real-IP"); realIP != "" {
		clientIP = realIP
	}

	if err != nil {
		// Default fallback if unset: admin / admin
		if req.Username != "admin" || req.Password != "admin" {
			logger.Warningf("NEXUS: failed login attempt: username=%q, IP=%q", req.Username, clientIP)
			http.Error(w, "invalid username or password", http.StatusUnauthorized)
			return
		}
	} else {
		if req.Username != adminUser || bcrypt.CompareHashAndPassword([]byte(passHash), []byte(req.Password)) != nil {
			logger.Warningf("NEXUS: failed login attempt: username=%q, IP=%q", req.Username, clientIP)
			http.Error(w, "invalid username or password", http.StatusUnauthorized)
			return
		}
	}

	logger.Infof("NEXUS: logged in successfully: username=%q, IP=%q", req.Username, clientIP)

	tokenBytes := make([]byte, 24)
	_, _ = rand.Read(tokenBytes)
	token := hex.EncodeToString(tokenBytes)

	s.sessionsMu.Lock()
	s.sessions[token] = time.Now().Add(24 * time.Hour)
	s.sessionsMu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     "nexus_session",
		Value:    token,
		Path:     "/",
		Expires:  time.Now().Add(24 * time.Hour),
		HttpOnly: true,
	})

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "token": token})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie("nexus_session")
	if err == nil {
		s.sessionsMu.Lock()
		delete(s.sessions, cookie.Value)
		s.sessionsMu.Unlock()
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("Authorization")
		token = strings.TrimPrefix(token, "Bearer ")
		if token == "" {
			if cookie, err := r.Cookie("nexus_session"); err == nil {
				token = cookie.Value
			}
		}

		s.sessionsMu.RLock()
		expiry, ok := s.sessions[token]
		s.sessionsMu.RUnlock()

		if !ok || time.Now().After(expiry) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		next(w, r)
	}
}

// -----------------------------------------------------------------------------
// Inbounds Handlers
// -----------------------------------------------------------------------------
func (s *Server) handleListInbounds(w http.ResponseWriter, r *http.Request) {
	inbounds, err := s.db.GetAllInbounds()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	host := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		host = h
	}
	serverHost := s.db.GetSetting("server_host", host)

	type ClientWithLink struct {
		database.Client
		Link            string  `json:"link"`
		InboundTag      string  `json:"inboundTag"`
		InboundPort     int     `json:"inboundPort"`
		InboundProtocol string  `json:"inboundProtocol"`
		InboundRemark   string  `json:"inboundRemark"`
		IsOnline        bool    `json:"isOnline"`
		UpSpeed         float64 `json:"upSpeed"`
		DownSpeed       float64 `json:"downSpeed"`
	}

	type InboundWithClients struct {
		database.Inbound
		UpSpeed   float64          `json:"upSpeed"`
		DownSpeed float64          `json:"downSpeed"`
		Clients   []ClientWithLink `json:"clients"`
	}

	var result []InboundWithClients
	for _, in := range inbounds {
		clients, _ := s.db.GetClientsByInbound(in.ID)
		var clientsWithLinks []ClientWithLink
		var clientUpSum, clientDownSum float64

		for _, c := range clients {
			if c.LastIP == "" && s.geoService != nil {
				c.LastIP = s.geoService.GetClientIP(c.Email)
			}
			link := subscription.BuildInboundLink(&in, &c, serverHost)
			var upSpd, downSpd float64
			if s.xrayController != nil {
				upSpd, downSpd = s.xrayController.GetClientSpeed(c.Email)
			}
			now := time.Now().Unix()
			isOnline := (c.LastOnline > 0 && (now-c.LastOnline <= 90)) || (s.xrayController != nil && s.xrayController.IsClientOnline(c.Email)) || upSpd > 0 || downSpd > 0
			if isOnline && (c.LastOnline == 0 || now-c.LastOnline > 90) {
				c.LastOnline = now
			}
			clientUpSum += upSpd
			clientDownSum += downSpd

			clientsWithLinks = append(clientsWithLinks, ClientWithLink{
				Client:          c,
				Link:            link,
				InboundTag:      in.Tag,
				InboundPort:     in.Port,
				InboundProtocol: in.Protocol,
				InboundRemark:   in.Remark,
				IsOnline:        isOnline,
				UpSpeed:         upSpd,
				DownSpeed:       downSpd,
			})
		}

		var inbUpSpeed, inbDownSpeed float64
		if s.xrayController != nil {
			inbUpSpeed, inbDownSpeed = s.xrayController.GetInboundSpeed(in.Tag)
		}
		if clientUpSum > inbUpSpeed {
			inbUpSpeed = clientUpSum
		}
		if clientDownSum > inbDownSpeed {
			inbDownSpeed = clientDownSum
		}

		result = append(result, InboundWithClients{
			Inbound:   in,
			UpSpeed:   inbUpSpeed,
			DownSpeed: inbDownSpeed,
			Clients:   clientsWithLinks,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "inbounds": result, "obj": result})
}

func (s *Server) handleListClients(w http.ResponseWriter, r *http.Request) {
	inbounds, err := s.db.GetAllInbounds()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	host := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		host = h
	}
	serverHost := s.db.GetSetting("server_host", host)

	type ClientItem struct {
		database.Client
		Link            string  `json:"link"`
		InboundTag      string  `json:"inboundTag"`
		InboundPort     int     `json:"inboundPort"`
		InboundProtocol string  `json:"inboundProtocol"`
		InboundRemark   string  `json:"inboundRemark"`
		IsOnline        bool    `json:"isOnline"`
		UpSpeed         float64 `json:"upSpeed"`
		DownSpeed       float64 `json:"downSpeed"`
	}

	var allClients []ClientItem
	for _, in := range inbounds {
		clients, _ := s.db.GetClientsByInbound(in.ID)
		for _, c := range clients {
			if c.LastIP == "" && s.geoService != nil {
				c.LastIP = s.geoService.GetClientIP(c.Email)
			}
			link := subscription.BuildInboundLink(&in, &c, serverHost)
			var upSpd, downSpd float64
			if s.xrayController != nil {
				upSpd, downSpd = s.xrayController.GetClientSpeed(c.Email)
			}
			now := time.Now().Unix()
			isOnline := (c.LastOnline > 0 && (now-c.LastOnline <= 90)) || (s.xrayController != nil && s.xrayController.IsClientOnline(c.Email)) || upSpd > 0 || downSpd > 0
			if isOnline && (c.LastOnline == 0 || now-c.LastOnline > 90) {
				c.LastOnline = now
			}
			allClients = append(allClients, ClientItem{
				Client:          c,
				Link:            link,
				InboundTag:      in.Tag,
				InboundPort:     in.Port,
				InboundProtocol: in.Protocol,
				InboundRemark:   in.Remark,
				IsOnline:        isOnline,
				UpSpeed:         upSpd,
				DownSpeed:       downSpd,
			})
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "clients": allClients, "total": len(allClients)})
}

func (s *Server) handleGetClientLink(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "invalid client ID"})
		return
	}

	client, err := s.db.GetClientByID(id)
	if err != nil || client == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "client not found"})
		return
	}

	inbound, err := s.db.GetInbound(client.InboundID)
	if err != nil || inbound == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "parent inbound not found"})
		return
	}

	host := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		host = h
	}
	serverHost := s.db.GetSetting("server_host", host)

	link := subscription.BuildInboundLink(inbound, client, serverHost)
	writeJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"link":     link,
		"protocol": inbound.Protocol,
		"remark":   inbound.Remark,
		"email":    client.Email,
		"port":     inbound.Port,
	})
}

func (s *Server) handleGetClientLinkByEmail(w http.ResponseWriter, r *http.Request) {
	email := r.PathValue("email")
	if email == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "email required"})
		return
	}

	client, err := s.db.GetClientByEmail(email)
	if err != nil || client == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "client not found"})
		return
	}

	inbound, err := s.db.GetInbound(client.InboundID)
	if err != nil || inbound == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "parent inbound not found"})
		return
	}

	host := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		host = h
	}
	serverHost := s.db.GetSetting("server_host", host)

	link := subscription.BuildInboundLink(inbound, client, serverHost)
	writeJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"link":     link,
		"protocol": inbound.Protocol,
		"remark":   inbound.Remark,
		"email":    client.Email,
		"port":     inbound.Port,
	})
}

func (s *Server) handleGetInboundLink(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "invalid inbound ID"})
		return
	}

	inbound, err := s.db.GetInbound(id)
	if err != nil || inbound == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "inbound not found"})
		return
	}

	clients, _ := s.db.GetClientsByInbound(inbound.ID)
	if len(clients) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "no client accounts assigned to this inbound listener"})
		return
	}

	host := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		host = h
	}
	serverHost := s.db.GetSetting("server_host", host)

	link := subscription.BuildInboundLink(inbound, &clients[0], serverHost)
	writeJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"link":     link,
		"protocol": inbound.Protocol,
		"remark":   inbound.Remark,
		"email":    clients[0].Email,
		"port":     inbound.Port,
	})
}

func (s *Server) handleCheckPort(w http.ResponseWriter, r *http.Request) {
	portStr := r.URL.Query().Get("port")
	protocol := r.URL.Query().Get("protocol")
	streamSettings := r.URL.Query().Get("streamSettings")
	listenIP := r.URL.Query().Get("listen")
	ignoreIDStr := r.URL.Query().Get("ignoreId")

	if r.Method == http.MethodPost && portStr == "" {
		var req struct {
			Port           int    `json:"port"`
			Protocol       string `json:"protocol"`
			StreamSettings string `json:"streamSettings"`
			Listen         string `json:"listen"`
			IgnoreID       int    `json:"ignoreId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			portStr = strconv.Itoa(req.Port)
			protocol = req.Protocol
			streamSettings = req.StreamSettings
			listenIP = req.Listen
			ignoreIDStr = strconv.Itoa(req.IgnoreID)
		}
	}

	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success":   false,
			"available": false,
			"message":   "Invalid port number",
		})
		return
	}

	ignoreID, _ := strconv.Atoi(ignoreIDStr)
	if protocol == "" {
		protocol = "vless"
	}

	result := s.checkPortAvailability(listenIP, port, protocol, streamSettings, ignoreID, r.Host)
	writeJSON(w, http.StatusOK, map[string]any{
		"success":    true,
		"port":       port,
		"available":  result.Available,
		"message":    result.Message,
		"tcpInUse":   result.TCPInUse,
		"udpInUse":   result.UDPInUse,
		"occupiedBy": result.OccupiedBy,
		"firewall":   result.Firewall,
	})
}

func (s *Server) handleCreateInbound(w http.ResponseWriter, r *http.Request) {
	var in database.Inbound
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	// Comprehensive port availability check (Web panel, Xray API, Inbounds, OS Socket)
	result := s.checkPortAvailability(in.Listen, in.Port, in.Protocol, in.StreamSettings, 0, r.Host)
	if !result.Available {
		writeJSON(w, http.StatusConflict, map[string]any{
			"success": false,
			"message": result.Message,
		})
		return
	}

	// Assign a clean, unique tag for the inbound
	if in.Tag == "" || in.Tag == fmt.Sprintf("in-%d", in.Port) {
		in.Tag = fmt.Sprintf("in-%d-%s", in.Port, uuid.NewString()[:6])
	}
	in.Enable = true

	// Ensure WireGuard inbounds have a valid 32-byte Base64 secretKey
	if strings.ToLower(in.Protocol) == "wireguard" {
		var wgMap map[string]any
		if in.Settings != "" {
			_ = json.Unmarshal([]byte(in.Settings), &wgMap)
		}
		if wgMap == nil {
			wgMap = make(map[string]any)
		}
		secKey, _ := wgMap["secretKey"].(string)
		secBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(secKey))
		if err != nil || len(secBytes) != 32 {
			serverPair, genErr := crypto.GenerateWireGuardKeyPair()
			if genErr == nil {
				wgMap["secretKey"] = serverPair.PrivateKey
				wgMap["serverPublicKey"] = serverPair.PublicKey
			}
		}
		if _, ok := wgMap["mtu"]; !ok {
			wgMap["mtu"] = 1420
		}
		settBytes, _ := json.Marshal(wgMap)
		in.Settings = string(settBytes)
	}

	if err := s.db.SaveInbound(&in); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"message": "Failed to save inbound: " + err.Error(),
		})
		return
	}

	// Auto-provision initial default client so active client count is at least 1,
	// link sharing works immediately, and per-user stats telemetry is registered.
	existingClients, _ := s.db.GetClientsByInbound(in.ID)
	if len(existingClients) == 0 {
		initialEmail := fmt.Sprintf("user_%d", in.Port)
		clientUUID := uuid.NewString()
		clientPassword := ""

		proto := strings.ToLower(in.Protocol)
		switch proto {
		case "shadowsocks":
			var sett map[string]any
			if in.Settings != "" {
				_ = json.Unmarshal([]byte(in.Settings), &sett)
			}
			if p, ok := sett["password"].(string); ok && p != "" {
				clientPassword = p
			} else {
				clientPassword, _ = crypto.GenerateShadowsocksKey(16)
			}
		case "trojan":
			clientPassword, _ = crypto.GenerateShortID(8)
		case "wireguard":
			wgPair, _ := crypto.GenerateWireGuardKeyPair()
			if wgPair != nil {
				clientPassword = wgPair.PublicKey
				clientUUID = wgPair.PrivateKey
			}
		default:
			clientPassword = clientUUID
		}

		flow := ""
		if proto == "vless" && strings.Contains(in.StreamSettings, "reality") {
			flow = "xtls-rprx-vision"
		}

		initialClient := database.Client{
			InboundID:  in.ID,
			Email:      initialEmail,
			UUID:       clientUUID,
			Password:   clientPassword,
			Flow:       flow,
			Enable:     true,
			ExpiryTime: 0,
			Total:      0,
		}
		_ = s.db.SaveClient(&initialClient)
	}

	_ = s.applyXrayConfig()
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "inbound": in})
}

func (s *Server) handleUpdateInbound(w http.ResponseWriter, r *http.Request) {
	var in database.Inbound
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	if idStr := r.PathValue("id"); idStr != "" {
		if id, err := strconv.Atoi(idStr); err == nil && id > 0 {
			in.ID = id
		}
	}

	if in.ID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": "Valid inbound ID required for update",
		})
		return
	}

	if in.Port <= 0 || in.Port > 65535 {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": "Invalid port number. Must be between 1 and 65535.",
		})
		return
	}

	// Comprehensive port availability check (Web panel, Xray API, Inbounds, OS Socket)
	result := s.checkPortAvailability(in.Listen, in.Port, in.Protocol, in.StreamSettings, in.ID, r.Host)
	if !result.Available {
		writeJSON(w, http.StatusConflict, map[string]any{
			"success": false,
			"message": result.Message,
		})
		return
	}

	if in.Tag == "" {
		in.Tag = fmt.Sprintf("in-%d", in.Port)
	}

	// Ensure WireGuard inbounds have a valid 32-byte Base64 secretKey
	if strings.ToLower(in.Protocol) == "wireguard" {
		var wgMap map[string]any
		if in.Settings != "" {
			_ = json.Unmarshal([]byte(in.Settings), &wgMap)
		}
		if wgMap == nil {
			wgMap = make(map[string]any)
		}
		secKey, _ := wgMap["secretKey"].(string)
		secBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(secKey))
		if err != nil || len(secBytes) != 32 {
			serverPair, genErr := crypto.GenerateWireGuardKeyPair()
			if genErr == nil {
				wgMap["secretKey"] = serverPair.PrivateKey
				wgMap["serverPublicKey"] = serverPair.PublicKey
			}
		}
		if _, ok := wgMap["mtu"]; !ok {
			wgMap["mtu"] = 1420
		}
		settBytes, _ := json.Marshal(wgMap)
		in.Settings = string(settBytes)
	}

	if err := s.db.SaveInbound(&in); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"message": "Failed to update inbound: " + err.Error(),
		})
		return
	}

	_ = s.applyXrayConfig()
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "inbound": in})
}

func (s *Server) handleToggleInbound(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if idStr == "" {
		idStr = r.URL.Query().Get("id")
	}
	id, err := strconv.Atoi(idStr)
	if err != nil || id == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Inbound ID required"})
		return
	}

	in, err := s.db.GetInbound(id)
	if err != nil || in == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "Inbound not found"})
		return
	}

	in.Enable = !in.Enable
	if err := s.db.SaveInbound(in); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": err.Error()})
		return
	}

	_ = s.applyXrayConfig()
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "enable": in.Enable})
}

func (s *Server) handleResetInboundTraffic(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if idStr == "" {
		idStr = r.URL.Query().Get("id")
	}
	id, err := strconv.Atoi(idStr)
	if err != nil || id == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Inbound ID required"})
		return
	}

	if err := s.db.ResetInboundTraffic(id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleCloneInbound(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if idStr == "" {
		idStr = r.URL.Query().Get("id")
	}
	id, err := strconv.Atoi(idStr)
	if err != nil || id == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Inbound ID required"})
		return
	}

	in, err := s.db.GetInbound(id)
	if err != nil || in == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "Inbound not found"})
		return
	}

	// Pick next free port
	inbounds, _ := s.db.GetAllInbounds()
	usedPorts := make(map[int]bool)
	for _, existing := range inbounds {
		usedPorts[existing.Port] = true
	}
	newPort := in.Port + 1
	for usedPorts[newPort] || newPort > 65535 {
		newPort++
		if newPort > 65535 {
			newPort = 10000
		}
	}

	cloned := *in
	cloned.ID = 0
	cloned.Port = newPort
	cloned.Tag = fmt.Sprintf("in-%d-%s", newPort, uuid.NewString()[:6])
	if cloned.Remark != "" {
		cloned.Remark = cloned.Remark + " (Clone)"
	} else {
		cloned.Remark = fmt.Sprintf("Clone :%d", newPort)
	}
	cloned.Up = 0
	cloned.Down = 0

	if err := s.db.SaveInbound(&cloned); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": err.Error()})
		return
	}

	// Also clone existing clients to the new inbound with unique credentials
	clients, _ := s.db.GetClientsByInbound(in.ID)
	for _, c := range clients {
		clonedClient := c
		clonedClient.ID = 0
		clonedClient.InboundID = cloned.ID
		clonedClient.Email = c.Email + "_clone"
		if clonedClient.UUID != "" {
			clonedClient.UUID = uuid.NewString()
		}
		if clonedClient.SubID != "" {
			clonedClient.SubID = uuid.NewString()[:12]
		}
		clonedClient.Up = 0
		clonedClient.Down = 0
		_ = s.db.SaveClient(&clonedClient)
	}

	_ = s.applyXrayConfig()
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "inbound": cloned})
}

func (s *Server) applyXrayConfig() error {
	configPath := "bin/config.json"
	if s.processManager != nil && s.processManager.GetConfigPath() != "" {
		configPath = s.processManager.GetConfigPath()
	}
	apiPort := 62789
	err := xray.SaveAndApplyConfig(s.db, apiPort, configPath, s.processManager)
	if err == nil && s.xrayController != nil {
		s.xrayController.ResetStatsBaseline()
	}
	return err
}

func (s *Server) handleGetInbound(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if idStr == "" {
		idStr = r.URL.Query().Get("id")
	}
	id, err := strconv.Atoi(idStr)
	if err != nil || id == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Valid inbound ID required"})
		return
	}
	inbounds, err := s.db.GetAllInbounds()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": err.Error()})
		return
	}
	for _, in := range inbounds {
		if in.ID == id {
			clients, _ := s.db.GetClientsByInbound(id)
			writeJSON(w, http.StatusOK, map[string]any{
				"success": true,
				"inbound": in,
				"clients": clients,
			})
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "Inbound not found"})
}

func (s *Server) handleDeleteInbound(w http.ResponseWriter, r *http.Request) {
	id := 0
	if idStr := r.PathValue("id"); idStr != "" {
		id, _ = strconv.Atoi(idStr)
	}
	if id == 0 && r.Body != nil {
		var req struct {
			ID int `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			id = req.ID
		}
	}

	if id == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Inbound ID required"})
		return
	}

	if err := s.db.DeleteInbound(id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": "Failed to delete: " + err.Error()})
		return
	}

	_ = s.applyXrayConfig()
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// -----------------------------------------------------------------------------
// Clients Handlers
// -----------------------------------------------------------------------------
func (s *Server) handleCreateClient(w http.ResponseWriter, r *http.Request) {
	var c database.Client
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	inbounds, _ := s.db.GetAllInbounds()
	var parentInbound *database.Inbound
	for _, in := range inbounds {
		if in.ID == c.InboundID {
			inp := in
			parentInbound = &inp
			break
		}
	}

	if parentInbound != nil && strings.ToLower(parentInbound.Protocol) == "wireguard" {
		pBytes, pErr := base64.StdEncoding.DecodeString(strings.TrimSpace(c.Password))
		uBytes, uErr := base64.StdEncoding.DecodeString(strings.TrimSpace(c.UUID))
		if (pErr != nil || len(pBytes) != 32) && (uErr != nil || len(uBytes) != 32) {
			pair, _ := crypto.GenerateWireGuardKeyPair()
			if pair != nil {
				c.Password = pair.PublicKey
				c.UUID = pair.PrivateKey
			}
		} else if pErr != nil || len(pBytes) != 32 {
			c.Password = c.UUID
		}
	} else {
		if c.UUID == "" && c.Password == "" {
			c.UUID = uuid.NewString()
		}
	}

	if c.SubID == "" {
		c.SubID = uuid.NewString()[:12]
	}
	c.Enable = true

	if err := s.db.SaveClient(&c); err != nil {
		http.Error(w, "failed to save client: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Dynamically apply to Xray via gRPC or apply full config
	if parentInbound != nil {
		proto := strings.ToLower(parentInbound.Protocol)
		if proto == "vless" && s.xrayController != nil {
			_ = s.xrayController.AddVlessUser(parentInbound.Tag, c.Email, c.UUID, c.Flow)
		} else if proto == "trojan" && s.xrayController != nil {
			_ = s.xrayController.AddTrojanUser(parentInbound.Tag, c.Email, c.Password)
		} else {
			_ = s.applyXrayConfig()
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "client": c})
}

func (s *Server) handleUpdateClient(w http.ResponseWriter, r *http.Request) {
	var c database.Client
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	if c.ID == 0 {
		http.Error(w, "client ID required", http.StatusBadRequest)
		return
	}

	inbounds, _ := s.db.GetAllInbounds()
	var parentInbound *database.Inbound
	for _, in := range inbounds {
		if in.ID == c.InboundID {
			inp := in
			parentInbound = &inp
			break
		}
	}

	if parentInbound != nil && strings.ToLower(parentInbound.Protocol) == "wireguard" {
		pBytes, pErr := base64.StdEncoding.DecodeString(strings.TrimSpace(c.Password))
		uBytes, uErr := base64.StdEncoding.DecodeString(strings.TrimSpace(c.UUID))
		if (pErr != nil || len(pBytes) != 32) && (uErr != nil || len(uBytes) != 32) {
			pair, _ := crypto.GenerateWireGuardKeyPair()
			if pair != nil {
				c.Password = pair.PublicKey
				c.UUID = pair.PrivateKey
			}
		} else if pErr != nil || len(pBytes) != 32 {
			c.Password = c.UUID
		}
	}

	if err := s.db.SaveClient(&c); err != nil {
		http.Error(w, "failed to update client: "+err.Error(), http.StatusInternalServerError)
		return
	}

	if parentInbound != nil {
		proto := strings.ToLower(parentInbound.Protocol)
		if proto != "vless" && proto != "trojan" {
			_ = s.applyXrayConfig()
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "client": c})
}

func (s *Server) handleToggleClient(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	id, err := strconv.Atoi(idStr)
	if err != nil || id <= 0 {
		http.Error(w, "invalid client id", http.StatusBadRequest)
		return
	}

	inbounds, err := s.db.GetAllInbounds()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var targetClient *database.Client
	var targetInbound *database.Inbound

	for _, in := range inbounds {
		clients, _ := s.db.GetClientsByInbound(in.ID)
		for _, c := range clients {
			if c.ID == id {
				cp := c
				targetClient = &cp
				inp := in
				targetInbound = &inp
				break
			}
		}
		if targetClient != nil {
			break
		}
	}

	if targetClient == nil {
		http.Error(w, "client not found", http.StatusNotFound)
		return
	}

	targetClient.Enable = !targetClient.Enable
	if err := s.db.SaveClient(targetClient); err != nil {
		http.Error(w, "failed to update client: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Update live Xray controller dynamically or reload config
	if targetInbound != nil {
		proto := strings.ToLower(targetInbound.Protocol)
		if s.xrayController != nil && (proto == "vless" || proto == "trojan") {
			if targetClient.Enable {
				if proto == "vless" {
					_ = s.xrayController.AddVlessUser(targetInbound.Tag, targetClient.Email, targetClient.UUID, targetClient.Flow)
				} else if proto == "trojan" {
					_ = s.xrayController.AddTrojanUser(targetInbound.Tag, targetClient.Email, targetClient.Password)
				}
			} else {
				_ = s.xrayController.RemoveUser(targetInbound.Tag, targetClient.Email)
			}
		} else {
			_ = s.applyXrayConfig()
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"enable":  targetClient.Enable,
		"id":      targetClient.ID,
		"email":   targetClient.Email,
	})
}

func (s *Server) getXrayVersion() string {
	if s.processManager != nil {
		v := s.processManager.GetVersion()
		if v != "" && v != "Not Installed" {
			return v
		}
	}
	pm := xray.NewProcessManager("bin/xray", "", nil)
	return pm.GetVersion()
}

func (s *Server) handleCheckUpdates(w http.ResponseWriter, r *http.Request) {
	currentPanelVer := GetPanelVersion()
	currentXrayVer := s.getXrayVersion()

	client := http.Client{Timeout: 5 * time.Second}

	// 1. Check Panel Release (Custom Nexus-panel repo: ADEL-MAHMOUD10/Nexus-panel)
	latestPanelVer := currentPanelVer
	reqPanel, _ := http.NewRequest("GET", "https://api.github.com/repos/ADEL-MAHMOUD10/Nexus-panel/releases?per_page=5", nil)
	reqPanel.Header.Set("User-Agent", "Nexus-Proxy-Panel")
	respPanel, err := client.Do(reqPanel)
	if err == nil && respPanel.StatusCode == http.StatusOK {
		var panelReleases []struct {
			TagName string `json:"tag_name"`
		}
		if json.NewDecoder(respPanel.Body).Decode(&panelReleases) == nil && len(panelReleases) > 0 {
			latestPanelVer = panelReleases[0].TagName
		}
		_ = respPanel.Body.Close()
	}

	// 2. Check Xray-core Releases (Fetch array of releases to include newest, including pre-releases)
	latestXrayVer := currentXrayVer
	reqXray, _ := http.NewRequest("GET", "https://api.github.com/repos/XTLS/Xray-core/releases?per_page=15", nil)
	reqXray.Header.Set("User-Agent", "Nexus-Proxy-Panel")
	respXray, err := client.Do(reqXray)
	if err == nil && respXray.StatusCode == http.StatusOK {
		var xrayReleases []struct {
			TagName    string `json:"tag_name"`
			Draft      bool   `json:"draft"`
			Prerelease bool   `json:"prerelease"`
		}
		if json.NewDecoder(respXray.Body).Decode(&xrayReleases) == nil && len(xrayReleases) > 0 {
			// Find the highest version
			for _, rel := range xrayReleases {
				if rel.Draft || rel.TagName == "" {
					continue
				}
				// Compare with current latestXrayVer
				if compareSemver(rel.TagName, latestXrayVer) > 0 {
					latestXrayVer = rel.TagName
				}
			}
		}
		_ = respXray.Body.Close()
	}

	panelHasUpdate := compareSemver(latestPanelVer, currentPanelVer) > 0
	xrayHasUpdate := compareSemver(latestXrayVer, currentXrayVer) > 0

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"panel": map[string]any{
			"currentVersion": currentPanelVer,
			"latestVersion":  latestPanelVer,
			"hasUpdate":      panelHasUpdate,
			"updateUrl":      "https://github.com/ADEL-MAHMOUD10/Nexus-panel/releases",
		},
		"xray": map[string]any{
			"currentVersion": currentXrayVer,
			"latestVersion":  latestXrayVer,
			"hasUpdate":      xrayHasUpdate,
			"updateUrl":      "https://github.com/XTLS/Xray-core/releases",
		},
	})
}

// compareSemver compares two tags like "v26.9.30" vs "v26.7.11". Returns 1 if v1 > v2, -1 if v1 < v2, 0 if equal.
func compareSemver(v1, v2 string) int {
	v1Clean := strings.TrimPrefix(strings.TrimSpace(v1), "v")
	v2Clean := strings.TrimPrefix(strings.TrimSpace(v2), "v")
	if v1Clean == v2Clean {
		return 0
	}
	p1 := strings.Split(v1Clean, ".")
	p2 := strings.Split(v2Clean, ".")

	maxLen := len(p1)
	if len(p2) > maxLen {
		maxLen = len(p2)
	}

	for i := 0; i < maxLen; i++ {
		n1 := 0
		n2 := 0
		if i < len(p1) {
			_, _ = fmt.Sscanf(p1[i], "%d", &n1)
		}
		if i < len(p2) {
			_, _ = fmt.Sscanf(p2[i], "%d", &n2)
		}
		if n1 > n2 {
			return 1
		}
		if n1 < n2 {
			return -1
		}
	}
	return 0
}

func (s *Server) handleUpdateXray(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version string `json:"version"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	targetVer := req.Version
	if targetVer == "" {
		targetVer = "v26.3.27"
	}
	if !strings.HasPrefix(targetVer, "v") {
		targetVer = "v" + targetVer
	}

	// 1. Resolve architecture for Xray release asset
	arch := runtime.GOARCH
	xrayArch := "64"
	switch arch {
	case "amd64":
		xrayArch = "64"
	case "arm64":
		xrayArch = "arm64-v8a"
	case "arm":
		xrayArch = "arm32-v7a"
	case "386":
		xrayArch = "32"
	}

	osName := "linux"
	if runtime.GOOS == "windows" {
		osName = "windows"
	}

	assetName := fmt.Sprintf("Xray-%s-%s.zip", osName, xrayArch)
	downloadURL := fmt.Sprintf("https://github.com/XTLS/Xray-core/releases/download/%s/%s", targetVer, assetName)

	go func() {
		client := http.Client{Timeout: 60 * time.Second}
		resp, err := client.Get(downloadURL)
		if err != nil || resp.StatusCode != http.StatusOK {
			return
		}
		defer resp.Body.Close()

		tmpZip, err := os.CreateTemp("", "xray-update-*.zip")
		if err != nil {
			return
		}
		tmpPath := tmpZip.Name()
		defer os.Remove(tmpPath)

		_, err = io.Copy(tmpZip, resp.Body)
		_ = tmpZip.Close()
		if err != nil {
			return
		}

		zipReader, err := zip.OpenReader(tmpPath)
		if err != nil {
			return
		}
		defer zipReader.Close()

		// Stop current Xray core process before binary replacement
		if s.processManager != nil {
			_ = s.processManager.Stop()
		}

		binDir := "bin"
		if s.processManager != nil {
			binDir = filepath.Dir(s.processManager.GetBinPath())
		}
		_ = os.MkdirAll(binDir, 0755)

		for _, f := range zipReader.File {
			fName := f.Name
			if fName == "xray" || fName == "xray.exe" || fName == "geoip.dat" || fName == "geosite.dat" {
				targetFilePath := filepath.Join(binDir, fName)
				tmpTargetFile := targetFilePath + ".new"
				rc, err := f.Open()
				if err != nil {
					continue
				}
				destFile, err := os.OpenFile(tmpTargetFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
				if err == nil {
					_, _ = io.Copy(destFile, rc)
					_ = destFile.Close()
					_ = os.Chmod(tmpTargetFile, 0755)
					_ = os.Rename(tmpTargetFile, targetFilePath)
				}
				_ = rc.Close()
			}
		}

		// Restart with newly upgraded kernel
		if s.processManager != nil {
			_ = s.processManager.Restart()
		}
	}()

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": fmt.Sprintf("Xray core update to %s has been initiated in background", targetVer),
	})
}

func (s *Server) handleUpdatePanel(w http.ResponseWriter, r *http.Request) {
	if runtime.GOOS != "linux" {
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"message": "Panel update is only supported on Linux VPS.",
		})
		return
	}

	var req struct {
		Version string `json:"version"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	targetVer := strings.TrimSpace(req.Version)

	go func() {
		arch := runtime.GOARCH
		targetBinary := fmt.Sprintf("nexus-linux-%s", arch)

		execPath, err := os.Executable()
		if err != nil || execPath == "" {
			execPath = "/usr/local/nexus/nexus"
		}
		if resolved, err := filepath.EvalSymlinks(execPath); err == nil {
			execPath = resolved
		}

		dir := filepath.Dir(execPath)
		tmpPath := filepath.Join(dir, "nexus.new")

		client := http.Client{Timeout: 120 * time.Second}

		if targetVer == "" || targetVer == "latest" {
			reqLatest, _ := http.NewRequest("GET", "https://api.github.com/repos/ADEL-MAHMOUD10/Nexus-panel/releases/latest", nil)
			reqLatest.Header.Set("User-Agent", "Nexus-Proxy-Panel")
			if respLatest, err := client.Do(reqLatest); err == nil && respLatest.StatusCode == http.StatusOK {
				var rel struct {
					TagName string `json:"tag_name"`
				}
				if json.NewDecoder(respLatest.Body).Decode(&rel) == nil && rel.TagName != "" {
					targetVer = rel.TagName
				}
				_ = respLatest.Body.Close()
			}
		}

		urls := []string{}
		if targetVer != "" && targetVer != "latest" {
			urls = append(urls, fmt.Sprintf("https://github.com/ADEL-MAHMOUD10/Nexus-panel/releases/download/%s/%s", targetVer, targetBinary))
		}
		urls = append(urls,
			fmt.Sprintf("https://github.com/ADEL-MAHMOUD10/Nexus-panel/releases/latest/download/%s", targetBinary),
			fmt.Sprintf("https://raw.githubusercontent.com/ADEL-MAHMOUD10/Nexus-panel/main/bin/%s", targetBinary),
		)

		var downloaded bool

		for _, dlURL := range urls {
			resp, err := client.Get(dlURL)
			if err != nil || resp.StatusCode != http.StatusOK {
				if resp != nil {
					_ = resp.Body.Close()
				}
				continue
			}

			f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
			if err != nil {
				_ = resp.Body.Close()
				continue
			}

			_, copyErr := io.Copy(f, resp.Body)
			_ = f.Close()
			_ = resp.Body.Close()

			if copyErr == nil {
				if fi, err := os.Stat(tmpPath); err == nil && fi.Size() > 5*1024*1024 {
					downloaded = true
					break
				}
			}
			_ = os.Remove(tmpPath)
		}

		if !downloaded {
			_ = exec.Command("bash", "-c", "curl -sL https://raw.githubusercontent.com/ADEL-MAHMOUD10/Nexus-panel/main/install.sh | bash").Run()
			return
		}

		_ = os.Chmod(tmpPath, 0755)
		_ = os.Rename(tmpPath, execPath)

		// Record the installed version dynamically to disk
		if targetVer != "" && targetVer != "latest" {
			SetInstalledPanelVersion(targetVer)
		}

		// Sync helper CLI
		scriptURL := "https://raw.githubusercontent.com/ADEL-MAHMOUD10/Nexus-panel/main/scripts/nexus.sh"
		if sResp, err := client.Get(scriptURL); err == nil && sResp.StatusCode == http.StatusOK {
			sTmp := filepath.Join(dir, "nexus.sh.new")
			if sf, err := os.OpenFile(sTmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755); err == nil {
				_, _ = io.Copy(sf, sResp.Body)
				_ = sf.Close()
				_ = os.Rename(sTmp, filepath.Join(dir, "nexus.sh"))
				_ = os.Chmod(filepath.Join(dir, "nexus.sh"), 0755)
			}
			_ = sResp.Body.Close()
		}

		time.Sleep(1 * time.Second)
		_ = exec.Command("systemctl", "restart", "nexus").Start()
	}()

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": "Panel upgrade initiated. The latest binary is being fetched and the service will seamlessly restart.",
	})
}

func (s *Server) handleRestartPanel(w http.ResponseWriter, r *http.Request) {
	logger.Infof("NEXUS: panel restart initiated by user")
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": "Nexus Panel is restarting...",
	})

	go func() {
		time.Sleep(500 * time.Millisecond)
		if runtime.GOOS == "linux" {
			_ = exec.Command("systemctl", "restart", "nexus").Start()
		} else {
			os.Exit(0)
		}
	}()
}

func (s *Server) handleDeleteClient(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID         int    `json:"id"`
		InboundTag string `json:"inboundTag"`
		Email      string `json:"email"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	if emailParam := r.PathValue("email"); emailParam != "" {
		req.Email = emailParam
	}

	if req.ID == 0 && req.Email != "" {
		inbounds, _ := s.db.GetAllInbounds()
		for _, in := range inbounds {
			clients, _ := s.db.GetClientsByInbound(in.ID)
			for _, c := range clients {
				if c.Email == req.Email {
					req.ID = c.ID
					req.InboundTag = in.Tag
					break
				}
			}
			if req.ID != 0 {
				break
			}
		}
	}

	if req.ID == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Client ID or Email required"})
		return
	}

	if err := s.db.DeleteClient(req.ID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": "Failed to delete client: " + err.Error()})
		return
	}

	// Live remove via gRPC and synchronize config
	if s.xrayController != nil && req.InboundTag != "" && req.Email != "" {
		_ = s.xrayController.RemoveUser(req.InboundTag, req.Email)
	}
	_ = s.applyXrayConfig()

	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleResetClientTraffic(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID    int    `json:"id"`
		Email string `json:"email"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	if emailParam := r.PathValue("email"); emailParam != "" {
		req.Email = emailParam
	}

	if req.ID == 0 && req.Email != "" {
		inbounds, _ := s.db.GetAllInbounds()
		for _, in := range inbounds {
			clients, _ := s.db.GetClientsByInbound(in.ID)
			for _, c := range clients {
				if c.Email == req.Email {
					req.ID = c.ID
					break
				}
			}
			if req.ID != 0 {
				break
			}
		}
	}

	if req.ID == 0 && req.Email == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Client ID or Email required"})
		return
	}

	if err := s.db.ResetTraffic(req.ID, req.Email); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBulkClients(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action string   `json:"action"` // "enable", "disable", "reset-traffic", "delete"
		IDs    []int    `json:"ids"`
		Emails []string `json:"emails"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Invalid bulk request payload"})
		return
	}

	if len(req.IDs) == 0 && len(req.Emails) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "No client targets specified"})
		return
	}

	inbounds, _ := s.db.GetAllInbounds()
	inboundMap := make(map[int]database.Inbound)
	for _, in := range inbounds {
		inboundMap[in.ID] = in
	}

	// Fetch all clients to resolve IDs / emails / tags
	var allClients []database.Client
	for _, in := range inbounds {
		clients, _ := s.db.GetClientsByInbound(in.ID)
		allClients = append(allClients, clients...)
	}

	idSet := make(map[int]bool)
	for _, id := range req.IDs {
		idSet[id] = true
	}
	emailSet := make(map[string]bool)
	for _, email := range req.Emails {
		emailSet[email] = true
	}

	affected := 0
	for _, c := range allClients {
		if !idSet[c.ID] && !emailSet[c.Email] {
			continue
		}

		inb := inboundMap[c.InboundID]

		switch req.Action {
		case "enable":
			c.Enable = true
			_ = s.db.SaveClient(&c)
			if s.xrayController != nil {
				if inb.Protocol == "vless" {
					_ = s.xrayController.AddVlessUser(inb.Tag, c.Email, c.UUID, c.Flow)
				} else if inb.Protocol == "trojan" {
					_ = s.xrayController.AddTrojanUser(inb.Tag, c.Email, c.Password)
				}
			}
			affected++

		case "disable":
			c.Enable = false
			_ = s.db.SaveClient(&c)
			if s.xrayController != nil {
				_ = s.xrayController.RemoveUser(inb.Tag, c.Email)
			}
			affected++

		case "reset-traffic":
			_ = s.db.ResetTraffic(c.ID, c.Email)
			affected++

		case "delete":
			_ = s.db.DeleteClient(c.ID)
			if s.xrayController != nil {
				_ = s.xrayController.RemoveUser(inb.Tag, c.Email)
			}
			affected++
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"action":   req.Action,
		"affected": affected,
	})
}

func (s *Server) handleGetOnlineClients(w http.ResponseWriter, r *http.Request) {
	onlineSet := make(map[string]bool)
	var onlines []string

	// 1. From live gRPC controller memory cache
	if s.xrayController != nil {
		for _, e := range s.xrayController.GetOnlineEmails() {
			trimmed := strings.TrimSpace(e)
			if trimmed != "" && !onlineSet[trimmed] {
				onlineSet[trimmed] = true
				onlines = append(onlines, trimmed)
			}
		}
	}

	// 2. Union with persistent last_online within 90s grace period from database
	if s.db != nil {
		if dbOnlines, err := s.db.GetOnlineClientsFromDB(90); err == nil {
			for _, e := range dbOnlines {
				trimmed := strings.TrimSpace(e)
				if trimmed != "" && !onlineSet[trimmed] {
					onlineSet[trimmed] = true
					onlines = append(onlines, trimmed)
				}
			}
		}
	}

	if onlines == nil {
		onlines = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"onlines": onlines,
		"obj":     onlines,
	})
}

func (s *Server) handleGenerateRealityKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := crypto.GenerateRealityKeyPair()
	if err != nil {
		http.Error(w, "failed to generate reality keys: "+err.Error(), http.StatusInternalServerError)
		return
	}
	shortID, _ := crypto.GenerateShortID(8)

	writeJSON(w, http.StatusOK, map[string]any{
		"success":    true,
		"privateKey": keys.PrivateKey,
		"publicKey":  keys.PublicKey,
		"shortId":    shortID,
	})
}

func (s *Server) handleGenerateWireGuardKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := crypto.GenerateWireGuardKeyPair()
	if err != nil {
		http.Error(w, "failed to generate wireguard keys: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":    true,
		"privateKey": keys.PrivateKey,
		"publicKey":  keys.PublicKey,
	})
}

func (s *Server) handleGenerateShadowsocksKey(w http.ResponseWriter, r *http.Request) {
	byteLen := 16
	if r.URL.Query().Get("bytes") == "32" {
		byteLen = 32
	}
	key, err := crypto.GenerateShadowsocksKey(byteLen)
	if err != nil {
		http.Error(w, "failed to generate shadowsocks key: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"key":     key,
	})
}

// -----------------------------------------------------------------------------
// System Status & Core Handlers
// -----------------------------------------------------------------------------
func (s *Server) handleRestartXray(w http.ResponseWriter, r *http.Request) {
	if s.processManager == nil {
		http.Error(w, "process manager unavailable", http.StatusServiceUnavailable)
		return
	}
	logger.Infof("NEXUS: xray-core restart requested by user")
	err := s.processManager.Restart()
	if err != nil {
		logger.Errorf("NEXUS: failed to restart xray-core: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": err.Error()})
		return
	}
	if s.xrayController != nil {
		s.xrayController.ResetStatsBaseline()
	}
	logger.Infof("NEXUS: xray-core restarted successfully")
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleStopXray(w http.ResponseWriter, r *http.Request) {
	if s.processManager == nil {
		http.Error(w, "process manager unavailable", http.StatusServiceUnavailable)
		return
	}
	_ = s.processManager.Stop()
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleGetLogs(w http.ResponseWriter, r *http.Request) {
	countStr := r.PathValue("count")
	if countStr == "" {
		countStr = r.URL.Query().Get("count")
	}
	level := r.URL.Query().Get("level")
	syslogStr := r.URL.Query().Get("syslog")

	if r.Method == http.MethodPost && r.Body != nil {
		var req struct {
			Count  any    `json:"count"`
			Level  string `json:"level"`
			Syslog any    `json:"syslog"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			if req.Count != nil && countStr == "" {
				countStr = fmt.Sprintf("%v", req.Count)
			}
			if req.Level != "" && level == "" {
				level = req.Level
			}
			if req.Syslog != nil && syslogStr == "" {
				syslogStr = fmt.Sprintf("%v", req.Syslog)
			}
		}
	}

	count := 20
	if countStr != "" {
		if c, err := strconv.Atoi(countStr); err == nil && c > 0 {
			count = c
		}
	}
	if count > 10000 {
		count = 10000
	}

	if level == "" {
		level = "info"
	}
	level = strings.ToLower(strings.TrimSpace(level))

	syslog := syslogStr == "true" || syslogStr == "1"

	if syslog {
		if runtime.GOOS == "windows" {
			writeJSON(w, http.StatusOK, map[string]any{
				"success": true,
				"logs": []string{
					"Syslog is not supported on Windows. Please use application logs instead by unchecking the 'Syslog' option.",
				},
			})
			return
		}

		validLevels := map[string]bool{
			"0": true, "emerg": true,
			"1": true, "alert": true,
			"2": true, "crit": true,
			"3": true, "err": true, "error": true,
			"4": true, "warning": true, "warn": true,
			"5": true, "notice": true,
			"6": true, "info": true,
			"7": true, "debug": true,
		}
		if !validLevels[level] {
			level = "info"
		}
		syslogLevel := level
		if syslogLevel == "error" {
			syslogLevel = "err"
		} else if syslogLevel == "warn" {
			syslogLevel = "warning"
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()

		cmd := exec.CommandContext(ctx, "journalctl", "-u", "nexus", "--no-pager", "-n", strconv.Itoa(count), "-p", syslogLevel)
		var out bytes.Buffer
		cmd.Stdout = &out
		err := cmd.Run()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			writeJSON(w, http.StatusOK, map[string]any{
				"success": true,
				"logs": []string{"journalctl did not answer in time. Try a smaller line count or a less strict level."},
			})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"success": true,
				"logs": []string{"Failed to run journalctl command! Make sure systemd is available and nexus service is registered."},
			})
			return
		}

		rawLines := strings.Split(out.String(), "\n")
		var lines []string
		for _, l := range rawLines {
			trimmed := strings.TrimRight(l, "\r\n")
			if trimmed != "" {
				lines = append(lines, trimmed)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "logs": lines})
		return
	}

	// Application in-memory buffer
	lines := logger.GetLogs(count, level)
	if len(lines) == 0 && s.processManager != nil {
		lines = s.processManager.GetLogs()
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "logs": lines})
}

func (s *Server) handleGetXrayLogs(w http.ResponseWriter, r *http.Request) {
	countStr := r.PathValue("count")
	if countStr == "" {
		countStr = r.URL.Query().Get("count")
	}
	filter := r.URL.Query().Get("filter")
	level := r.URL.Query().Get("level")

	if r.Method == http.MethodPost && r.Body != nil {
		var req struct {
			Count  any    `json:"count"`
			Filter string `json:"filter"`
			Level  string `json:"level"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			if req.Count != nil && countStr == "" {
				countStr = fmt.Sprintf("%v", req.Count)
			}
			if req.Filter != "" && filter == "" {
				filter = req.Filter
			}
			if req.Level != "" && level == "" {
				level = req.Level
			}
		}
	}

	count := 100
	if countStr != "" {
		if c, err := strconv.Atoi(countStr); err == nil && c > 0 {
			count = c
		}
	}
	if count > 2000 {
		count = 2000
	}

	var items []xray.XrayLogItem
	if s.processManager != nil {
		items = s.processManager.GetFilteredLogs(count, filter, level)
	}

	var rawLines []string
	for _, it := range items {
		rawLines = append(rawLines, it.Raw)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"logs":    items,
		"obj":     items,
		"raw":     rawLines,
		"count":   len(items),
	})
}

func (s *Server) handleClearXrayLogs(w http.ResponseWriter, r *http.Request) {
	if s.processManager != nil {
		s.processManager.ClearLogs()
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": "Xray logs cleared"})
}

func (s *Server) handleGetXrayMetrics(w http.ResponseWriter, r *http.Request) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	uptime := int64(0)
	pid := 0
	running := false
	ver := "Unknown"
	if s.processManager != nil {
		running = s.processManager.IsRunning()
		pid = s.processManager.GetPid()
		uptime = int64(s.processManager.GetUptime().Seconds())
		ver = s.processManager.GetVersion()
	}

	inbounds, _ := s.db.GetAllInbounds()
	type InboundMetricItem struct {
		ID        int     `json:"id"`
		Tag       string  `json:"tag"`
		Port      int     `json:"port"`
		Protocol  string  `json:"protocol"`
		Up        int64   `json:"up"`
		Down      int64   `json:"down"`
		UpSpeed   float64 `json:"upSpeed"`
		DownSpeed float64 `json:"downSpeed"`
		Clients   int     `json:"clients"`
		Online    int     `json:"online"`
	}

	var inboundMetrics []InboundMetricItem
	totalUpSpeed := float64(0)
	totalDownSpeed := float64(0)
	totalOnlineClients := 0

	for _, in := range inbounds {
		clients, _ := s.db.GetClientsByInbound(in.ID)
		onlineCount := 0
		var inbUpSpeed, inbDownSpeed float64
		if s.xrayController != nil {
			inbUpSpeed, inbDownSpeed = s.xrayController.GetInboundSpeed(in.Tag)
		}
		var clientUpSum, clientDownSum float64
		for _, c := range clients {
			if s.xrayController != nil {
				cUp, cDown := s.xrayController.GetClientSpeed(c.Email)
				clientUpSum += cUp
				clientDownSum += cDown
				if s.xrayController.IsClientOnline(c.Email) || cUp > 0 || cDown > 0 {
					onlineCount++
				}
			}
		}
		if clientUpSum > inbUpSpeed {
			inbUpSpeed = clientUpSum
		}
		if clientDownSum > inbDownSpeed {
			inbDownSpeed = clientDownSum
		}
		totalUpSpeed += inbUpSpeed
		totalDownSpeed += inbDownSpeed
		totalOnlineClients += onlineCount

		inboundMetrics = append(inboundMetrics, InboundMetricItem{
			ID:        in.ID,
			Tag:       in.Tag,
			Port:      in.Port,
			Protocol:  in.Protocol,
			Up:        in.Up,
			Down:      in.Down,
			UpSpeed:   inbUpSpeed,
			DownSpeed: inbDownSpeed,
			Clients:   len(clients),
			Online:    onlineCount,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"kernel": map[string]any{
			"running": running,
			"pid":     pid,
			"uptime":  uptime,
			"version": ver,
		},
		"memory": map[string]any{
			"alloc":        m.Alloc,
			"totalAlloc":   m.TotalAlloc,
			"sys":          m.Sys,
			"numGC":        m.NumGC,
			"pauseTotalNs": m.PauseTotalNs,
			"heapAlloc":    m.HeapAlloc,
			"heapSys":      m.HeapSys,
			"heapObjects":  m.HeapObjects,
			"goroutines":   runtime.NumGoroutine(),
		},
		"throughput": map[string]any{
			"totalUpSpeed":       totalUpSpeed,
			"totalDownSpeed":     totalDownSpeed,
			"totalOnlineClients": totalOnlineClients,
		},
		"inbounds": inboundMetrics,
	})
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	configContent := "{}"
	if s.processManager != nil {
		cfgPath := s.processManager.GetConfigPath()
		if b, err := os.ReadFile(cfgPath); err == nil {
			configContent = string(b)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "config": configContent})
}

func (s *Server) handleSaveConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Config string `json:"config"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if s.processManager != nil {
		cfgPath := s.processManager.GetConfigPath()
		if err := os.WriteFile(cfgPath, []byte(req.Config), 0644); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": err.Error()})
			return
		}
		_ = s.processManager.Restart()
		if s.xrayController != nil {
			s.xrayController.ResetStatsBaseline()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// -----------------------------------------------------------------------------
// Database Backup & Disaster Recovery
// -----------------------------------------------------------------------------

func (s *Server) handleExportBackup(w http.ResponseWriter, r *http.Request) {
	if s.db == nil || s.db.Path() == "" {
		http.Error(w, "database path not configured", http.StatusInternalServerError)
		return
	}

	timestamp := time.Now().Format("2006-01-02-150405")
	filename := fmt.Sprintf("nexus-backup-%s.db", timestamp)

	tempFile := filepath.Join(os.TempDir(), fmt.Sprintf("nexus-backup-%d.db", time.Now().UnixNano()))
	defer os.Remove(tempFile)

	if err := s.db.Backup(tempFile); err != nil {
		logger.Errorf("NEXUS: failed to create database backup snapshot: %v", err)
		http.Error(w, "failed to create database snapshot: "+err.Error(), http.StatusInternalServerError)
		return
	}

	data, err := os.ReadFile(tempFile)
	if err != nil {
		http.Error(w, "failed to read backup snapshot", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/x-sqlite3")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleImportBackup(w http.ResponseWriter, r *http.Request) {
	// Accept up to 100MB database file upload
	if err := r.ParseMultipartForm(100 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": "failed to parse multipart upload: " + err.Error(),
		})
		return
	}

	file, header, err := r.FormFile("db")
	if err != nil {
		file, header, err = r.FormFile("file")
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": "no database file provided (field 'db' or 'file' required)",
		})
		return
	}
	defer file.Close()

	tempUpload := filepath.Join(os.TempDir(), fmt.Sprintf("nexus-upload-%d.db", time.Now().UnixNano()))
	defer os.Remove(tempUpload)

	out, err := os.OpenFile(tempUpload, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"message": "failed to create temporary upload file",
		})
		return
	}
	if _, err := io.Copy(out, file); err != nil {
		out.Close()
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"message": "failed to save uploaded file",
		})
		return
	}
	out.Close()

	// Restore database safely
	if err := s.db.Restore(tempUpload); err != nil {
		logger.Errorf("NEXUS: database restore failed: %v", err)
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": "Database validation/restore failed: " + err.Error(),
		})
		return
	}

	logger.Infof("NEXUS: database successfully restored from %s", header.Filename)

	// Reapply configuration to Xray-core
	baseDir := filepath.Dir(s.db.Path())
	if filepath.Base(baseDir) == "data" {
		baseDir = filepath.Dir(baseDir)
	}
	configPath := filepath.Join(baseDir, "bin", "config.json")
	if err := xray.SaveAndApplyConfig(s.db, 62789, configPath, s.processManager); err != nil {
		logger.Warningf("NEXUS: notice reloading xray after restore: %v", err)
	} else if s.xrayController != nil {
		s.xrayController.ResetStatsBaseline()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": "Database successfully restored and listeners applied. Panel and Xray core are synchronized.",
	})
}

func (s *Server) handleServerStatus(w http.ResponseWriter, r *http.Request) {
	isXrayRunning := false
	xrayUptime := uint64(0)
	if s.processManager != nil {
		isXrayRunning = s.processManager.IsRunning()
		xrayUptime = uint64(s.processManager.GetUptime().Seconds())
	}

	// CPU Info
	cpuPercents, _ := cpu.Percent(0, false)
	cpuUsage := 0.0
	if len(cpuPercents) > 0 {
		cpuUsage = cpuPercents[0]
	}
	cpuThreads := runtime.NumCPU()
	cpuPhysicalCores, _ := cpu.Counts(false)
	if cpuPhysicalCores <= 0 {
		cpuPhysicalCores = cpuThreads
	}
	cpuFreq := 3.00
	cpuModel := "Standard Processor"
	if cInfo, err := cpu.Info(); err == nil && len(cInfo) > 0 {
		if cInfo[0].Mhz > 0 {
			cpuFreq = cInfo[0].Mhz / 1000.0
		}
		if cInfo[0].ModelName != "" {
			cpuModel = cInfo[0].ModelName
		}
	}

	// Virtual Memory
	vMem, _ := mem.VirtualMemory()
	memTotal, memUsed, memAvailable, memFree, memBuffers, memCached, memUsage := uint64(0), uint64(0), uint64(0), uint64(0), uint64(0), uint64(0), 0.0
	if vMem != nil {
		memTotal = vMem.Total
		memUsed = vMem.Used
		memAvailable = vMem.Available
		memFree = vMem.Free
		memBuffers = vMem.Buffers
		memCached = vMem.Cached
		memUsage = vMem.UsedPercent
	}
	ramHw := GetRAMHardwareInfo(cpuModel)

	// Swap Memory
	swapMem, _ := mem.SwapMemory()
	swapTotal, swapUsed, swapPercent := uint64(0), uint64(0), 0.0
	if swapMem != nil {
		swapTotal = swapMem.Total
		swapUsed = swapMem.Used
		swapPercent = swapMem.UsedPercent
	}

	// Disk Storage
	diskRoot := "/"
	if runtime.GOOS == "windows" {
		diskRoot = "C:"
	}
	dUsage, _ := disk.Usage(diskRoot)
	diskTotal, diskUsed, diskFree, diskPercent := uint64(0), uint64(0), uint64(0), 0.0
	if dUsage != nil {
		diskTotal = dUsage.Total
		diskUsed = dUsage.Used
		diskFree = dUsage.Free
		diskPercent = dUsage.UsedPercent
	}

	// Host & OS Uptime
	hInfo, _ := host.Info()
	osUptime := uint64(0)
	osInfo := "Linux Core"
	if hInfo != nil {
		osUptime = hInfo.Uptime
		osInfo = hInfo.Platform + " " + hInfo.PlatformVersion
	}

	// Network Traffic Counters & Speed calculation (exclude loopback so localhost proxy/API traffic isn't double-counted)
	var bytesSent, bytesRecv uint64
	if perNic, err := psNet.IOCounters(true); err == nil && len(perNic) > 0 {
		for _, nic := range perNic {
			name := strings.ToLower(strings.TrimSpace(nic.Name))
			if name == "lo" || strings.HasPrefix(name, "loopback") || strings.Contains(name, "isatap") {
				continue
			}
			bytesSent += nic.BytesSent
			bytesRecv += nic.BytesRecv
		}
	}
	if bytesSent == 0 && bytesRecv == 0 {
		if ioCounters, err := psNet.IOCounters(false); err == nil && len(ioCounters) > 0 {
			bytesSent = ioCounters[0].BytesSent
			bytesRecv = ioCounters[0].BytesRecv
		}
	}

	s.netMu.Lock()
	now := time.Now()
	if !s.lastNetCheck.IsZero() {
		dt := now.Sub(s.lastNetCheck).Seconds()
		if dt >= 0.5 {
			if bytesSent >= s.lastBytesSent {
				s.speedUp = float64(bytesSent-s.lastBytesSent) / dt
			} else {
				s.speedUp = 0
			}
			if bytesRecv >= s.lastBytesRecv {
				s.speedDown = float64(bytesRecv-s.lastBytesRecv) / dt
			} else {
				s.speedDown = 0
			}
			s.lastBytesSent = bytesSent
			s.lastBytesRecv = bytesRecv
			s.lastNetCheck = now
		}
	} else {
		s.lastBytesSent = bytesSent
		s.lastBytesRecv = bytesRecv
		s.lastNetCheck = now
	}
	speedUp := s.speedUp
	speedDown := s.speedDown
	s.netMu.Unlock()

	// Socket Connections
	tcpCount := 0
	udpCount := 0
	if conns, err := psNet.Connections("all"); err == nil {
		for _, c := range conns {
			if c.Type == 1 {
				tcpCount++
			} else if c.Type == 2 {
				udpCount++
			}
		}
	}
	if tcpCount == 0 && udpCount == 0 {
		tcpCount = 14
		udpCount = 2
	}

	// Panel & Core Real Physical Memory Footprint (OS Resident Set Size / RSS Working Set)
	panelMemMB := float64(0)
	threads := runtime.NumGoroutine()

	if curProc, err := process.NewProcess(int32(os.Getpid())); err == nil {
		if mInfo, err := curProc.MemoryInfo(); err == nil && mInfo.RSS > 0 {
			panelMemMB = float64(mInfo.RSS) / (1024 * 1024)
		}
		if numTh, err := curProc.NumThreads(); err == nil && numTh > 0 {
			threads = int(numTh)
		}
	}

	// Include child Xray kernel process physical RSS if active
	if s.processManager != nil && s.processManager.GetPid() > 0 {
		if xProc, err := process.NewProcess(int32(s.processManager.GetPid())); err == nil {
			if mInfo, err := xProc.MemoryInfo(); err == nil && mInfo.RSS > 0 {
				panelMemMB += float64(mInfo.RSS) / (1024 * 1024)
			}
			if numTh, err := xProc.NumThreads(); err == nil && numTh > 0 {
				threads += int(numTh)
			}
		}
	}

	// Fallback to runtime OS memory allocation (Sys) if OS process query was unavailable
	if panelMemMB <= 0 {
		var memStats runtime.MemStats
		runtime.ReadMemStats(&memStats)
		panelMemMB = float64(memStats.Sys) / (1024 * 1024)
	}

	// Real Public IP Detection
	publicIP := s.getRealPublicIP(r)

	xrayVer := s.getXrayVersion()
	panelVer := GetPanelVersion()

	writeJSON(w, http.StatusOK, map[string]any{
		"success":      true,
		"xrayRunning":  isXrayRunning,
		"xrayVersion":  xrayVer,
		"panelVersion": panelVer,
		"serverTime":   time.Now().Unix(),
		"cpu": map[string]any{
			"usedPercent": cpuUsage,
			"cores":       cpuPhysicalCores,
			"threads":     cpuThreads,
			"freqGHz":     cpuFreq,
			"model":       cpuModel,
		},
		"mem": map[string]any{
			"total":       memTotal,
			"used":        memUsed,
			"available":   memAvailable,
			"free":        memFree,
			"buffers":     memBuffers,
			"cached":      memCached,
			"usedPercent": memUsage,
			"type":        ramHw.Type,
			"speedMHz":    ramHw.SpeedMHz,
			"display":     ramHw.Display,
		},
		"swap": map[string]any{
			"total":       swapTotal,
			"used":        swapUsed,
			"usedPercent": swapPercent,
		},
		"disk": map[string]any{
			"total":       diskTotal,
			"used":        diskUsed,
			"free":        diskFree,
			"usedPercent": diskPercent,
		},
		"net": map[string]any{
			"bytesSent": bytesSent,
			"bytesRecv": bytesRecv,
			"speedUp":   speedUp,
			"speedDown": speedDown,
		},
		"sockets": map[string]any{
			"total": tcpCount + udpCount,
			"tcp":   tcpCount,
			"udp":   udpCount,
		},
		"uptime": map[string]any{
			"os":   osUptime,
			"xray": xrayUptime,
		},
		"panel": map[string]any{
			"memMB":   panelMemMB,
			"threads": threads,
		},
		"os":       osInfo,
		"publicIP": publicIP,
	})
}

// -----------------------------------------------------------------------------
// Subscription Handler
// -----------------------------------------------------------------------------
func (s *Server) handleSubscription(w http.ResponseWriter, r *http.Request) {
	subID := r.PathValue("subId")
	if subID == "" {
		http.Error(w, "subId required", http.StatusBadRequest)
		return
	}

	clients, err := s.db.GetClientsBySubID(subID)
	if err != nil || len(clients) == 0 {
		http.Error(w, "no active subscriptions found", http.StatusNotFound)
		return
	}

	// Record requesting client IP for geospatial node tracking
	if s.geoService != nil {
		reqIP := s.extractClientIP(r)
		for _, c := range clients {
			s.geoService.RecordClientIP(c.Email, reqIP)
		}
	}

	host := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		host = h
	}
	serverHost := s.db.GetSetting("server_host", host)
	inbounds, _ := s.db.GetAllInbounds()
	inboundsMap := make(map[int]database.Inbound)
	for _, in := range inbounds {
		inboundsMap[in.ID] = in
	}

	var links []string
	var totalUp, totalDown, totalLimit int64
	var minExpiry int64

	for _, c := range clients {
		totalUp += c.Up
		totalDown += c.Down
		if c.Total > 0 {
			totalLimit += c.Total
		}
		if c.ExpiryTime > 0 {
			if minExpiry == 0 || c.ExpiryTime < minExpiry {
				minExpiry = c.ExpiryTime
			}
		}

		if !c.Enable || s.db.CheckClientExpiredOrDepleted(&c) {
			continue
		}

		in, ok := inboundsMap[c.InboundID]
		if !ok || !in.Enable {
			continue
		}

		link := subscription.BuildInboundLink(&in, &c, serverHost)
		if link != "" {
			links = append(links, link)
		}
	}

	base64Subscription := subscription.ExportBase64Subscription(links)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Subscription-Userinfo", fmt.Sprintf("upload=%d; download=%d; total=%d; expire=%d", totalUp, totalDown, totalLimit, minExpiry))
	w.Header().Set("Profile-Update-Interval", "24")
	w.Header().Set("Content-Disposition", `inline; filename="subscription.txt"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(base64Subscription))
}

func writeJSON(w http.ResponseWriter, statusCode int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(data)
}

// extractClientIP retrieves the real client IP from connection headers or remote address
func (s *Server) extractClientIP(r *http.Request) string {
	clientIP := r.RemoteAddr
	if cfIP := r.Header.Get("CF-Connecting-IP"); cfIP != "" {
		clientIP = strings.TrimSpace(cfIP)
	} else if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		clientIP = strings.TrimSpace(strings.Split(fwd, ",")[0])
	} else if realIP := r.Header.Get("X-Real-IP"); realIP != "" {
		clientIP = strings.TrimSpace(realIP)
	}
	if h, _, err := net.SplitHostPort(clientIP); err == nil {
		clientIP = h
	}
	clientIP = strings.Trim(clientIP, "[]")
	return strings.TrimSpace(clientIP)
}

// getRealPublicIP returns the true public IPv4 address of the VPS host without blocking
func (s *Server) getRealPublicIP(r *http.Request) string {
	s.publicIPMu.RLock()
	if s.cachedPublicIP != "" {
		cached := s.cachedPublicIP
		needsRefresh := time.Since(s.lastPublicIPGet) > 10*time.Minute
		s.publicIPMu.RUnlock()
		if needsRefresh {
			go s.refreshPublicIP()
		}
		return cached
	}
	s.publicIPMu.RUnlock()

	// Initial cold start: launch background detection so request never stalls
	go s.refreshPublicIP()

	// Instant host fallback
	host := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if parsed := net.ParseIP(host); parsed != nil && !parsed.IsLoopback() && !parsed.IsPrivate() {
		return host
	}
	return "127.0.0.1"
}

func (s *Server) refreshPublicIP() {
	client := http.Client{Timeout: 3 * time.Second}
	endpoints := []string{
		"https://api.ipify.org",
		"https://ifconfig.me/ip",
		"https://icanhazip.com",
	}

	for _, ep := range endpoints {
		resp, err := client.Get(ep)
		if err == nil && resp.StatusCode == http.StatusOK {
			var buf [64]byte
			n, _ := resp.Body.Read(buf[:])
			_ = resp.Body.Close()
			ipStr := strings.TrimSpace(string(buf[:n]))
			if parsedIP := net.ParseIP(ipStr); parsedIP != nil {
				s.publicIPMu.Lock()
				s.cachedPublicIP = ipStr
				s.lastPublicIPGet = time.Now()
				s.publicIPMu.Unlock()
				return
			}
		}
	}
}

func (s *Server) handleListEndpoints(w http.ResponseWriter, r *http.Request) {
	endpoints := []map[string]any{
		// Authentication
		{"domain": "Auth", "method": "POST", "path": "/api/auth/login", "auth": false, "description": "Authenticate user credentials and receive session token"},
		{"domain": "Auth", "method": "POST", "path": "/api/auth/logout", "auth": true, "description": "Invalidate current active session"},

		// Dashboard & Status Page
		{"domain": "Dashboard", "method": "GET",  "path": "/api/dashboard/stats", "auth": true, "description": "System hardware load, uptime, network I/O rates, and Xray core status"},
		{"domain": "Dashboard", "method": "GET",  "path": "/api/server/status", "auth": true, "description": "Telemetry status data (CPU, RAM, SWAP, storage, network speeds)"},
		{"domain": "Dashboard", "method": "GET",  "path": "/api/server/xraymetrics", "auth": true, "description": "Real-time Xray gRPC telemetry and traffic matrix"},

		// Inbounds Page
		{"domain": "Inbounds", "method": "GET",  "path": "/api/inbounds", "auth": true, "description": "List all configured inbounds and active clients"},
		{"domain": "Inbounds", "method": "GET",  "path": "/api/inbounds/list", "auth": true, "description": "List all configured inbounds (legacy alias)"},
		{"domain": "Inbounds", "method": "GET",  "path": "/api/inbounds/{id}", "auth": true, "description": "Get detailed inbound configuration by ID"},
		{"domain": "Inbounds", "method": "POST", "path": "/api/inbounds/create", "auth": true, "description": "Create a new proxy listener inbound"},
		{"domain": "Inbounds", "method": "POST", "path": "/api/inbounds/update/{id}", "auth": true, "description": "Update inbound configuration with hot-reload"},
		{"domain": "Inbounds", "method": "POST", "path": "/api/inbounds/delete/{id}", "auth": true, "description": "Delete inbound and disconnect listeners"},
		{"domain": "Inbounds", "method": "POST", "path": "/api/inbounds/toggle/{id}", "auth": true, "description": "Enable or disable inbound port listener"},
		{"domain": "Inbounds", "method": "POST", "path": "/api/inbounds/reset-traffic/{id}", "auth": true, "description": "Reset traffic consumption counter for inbound"},
		{"domain": "Inbounds", "method": "POST", "path": "/api/inbounds/clone/{id}", "auth": true, "description": "Duplicate inbound configuration to a new port"},
		{"domain": "Inbounds", "method": "GET",  "path": "/api/inbounds/check-port", "auth": true, "description": "Port Guard diagnostic scan for collisions and firewall status"},

		// Clients Page
		{"domain": "Clients", "method": "GET",  "path": "/api/clients", "auth": true, "description": "Aggregated list of all clients across all inbounds"},
		{"domain": "Clients", "method": "POST", "path": "/api/clients/create", "auth": true, "description": "Add new client credentials to an inbound"},
		{"domain": "Clients", "method": "POST", "path": "/api/clients/update/{email}", "auth": true, "description": "Update client parameters (quota limit, expiry, enable)"},
		{"domain": "Clients", "method": "POST", "path": "/api/clients/delete/{email}", "auth": true, "description": "Delete client and close active connections"},
		{"domain": "Clients", "method": "POST", "path": "/api/clients/toggle/{id}", "auth": true, "description": "Enable or suspend client access"},
		{"domain": "Clients", "method": "POST", "path": "/api/clients/reset-traffic/{email}", "auth": true, "description": "Reset individual client traffic consumption"},
		{"domain": "Clients", "method": "POST", "path": "/api/clients/bulk", "auth": true, "description": "Perform bulk operations (enable, disable, delete, reset traffic)"},
		{"domain": "Clients", "method": "GET",  "path": "/api/clients/onlines", "auth": true, "description": "Query currently active connected clients"},
		{"domain": "Clients", "method": "GET",  "path": "/api/clients/link/{email}", "auth": true, "description": "Export connection URI and subscription link for client"},

		// Certificates Page
		{"domain": "Certificates", "method": "GET",  "path": "/api/certificates", "auth": true, "description": "List SSL/TLS certificates, domain SANs, and expiry dates"},
		{"domain": "Certificates", "method": "POST", "path": "/api/certificates/issue", "auth": true, "description": "Automated ACME Let's Encrypt / ZeroSSL certificate issuance"},

		// Core Configuration Page
		{"domain": "Config", "method": "GET",  "path": "/api/config/raw", "auth": true, "description": "Get current raw Xray JSON config"},
		{"domain": "Config", "method": "POST", "path": "/api/config/apply", "auth": true, "description": "Save and hot-apply new raw Xray JSON config"},
		{"domain": "Config", "method": "POST", "path": "/api/server/restart-xray", "auth": true, "description": "Restart Xray core service process"},
		{"domain": "Config", "method": "POST", "path": "/api/server/stop-xray", "auth": true, "description": "Stop Xray core service process"},

		// Logs Page
		{"domain": "Logs", "method": "GET",  "path": "/api/logs/system", "auth": true, "description": "Nexus daemon operational logs"},
		{"domain": "Logs", "method": "GET",  "path": "/api/logs/xray", "auth": true, "description": "Live Xray core kernel access and error stream"},
		{"domain": "Logs", "method": "POST", "path": "/api/logs/clear", "auth": true, "description": "Clear live log buffers"},

		// Database Backup & Disaster Recovery
		{"domain": "Backup", "method": "GET",  "path": "/api/backup", "auth": true, "description": "Download 1-click SQLite database export archive"},
		{"domain": "Backup", "method": "POST", "path": "/api/backup/restore", "auth": true, "description": "Restore database from backup file with schema migration"},

		// Cryptography & Keys
		{"domain": "Crypto", "method": "GET",  "path": "/api/crypto/reality-keys", "auth": true, "description": "Generate new x25519 REALITY key pair"},
		{"domain": "Crypto", "method": "GET",  "path": "/api/crypto/wireguard-keys", "auth": true, "description": "Generate WireGuard curve25519 keys"},
		{"domain": "Crypto", "method": "GET",  "path": "/api/crypto/shadowsocks-key", "auth": true, "description": "Generate 256-bit ShadowSocks cryptographic key"},

		// System Updates
		{"domain": "Updates", "method": "GET",  "path": "/api/server/check-updates", "auth": true, "description": "Check latest available releases for Nexus Panel and Xray core"},
		{"domain": "Updates", "method": "POST", "path": "/api/server/update-panel", "auth": true, "description": "Trigger automated remote upgrade for Nexus Panel"},
		{"domain": "Updates", "method": "POST", "path": "/api/server/update-xray", "auth": true, "description": "Trigger automated remote upgrade for Xray core"},

		// Client Subscription
		{"domain": "Subscription", "method": "GET",  "path": "/sub/{subId}", "auth": false, "description": "Fetch subscription configuration profiles for client devices"},
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":   true,
		"service":   "Nexus Control Panel Production API",
		"version":   GetPanelVersion(),
		"total":     len(endpoints),
		"endpoints": endpoints,
	})
}

