package webserver

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/voidluo/trojan-go/internal/database"
	"github.com/voidluo/trojan-go/log"
	"gorm.io/gorm"
)

func (s *AdminServer) handleGetWebSocket(c *gin.Context) {
	keys := []string{"websocket_enabled", "websocket_path", "websocket_host"}
	values := make(map[string]string, len(keys))
	for _, k := range keys {
		var cfg database.Config
		switch err := s.db.Where("`key` = ?", k).First(&cfg).Error; {
		case err == nil:
			values[k] = cfg.Value
		case errors.Is(err, gorm.ErrRecordNotFound):
			values[k] = ""
		default:
			log.Errorf("websocket config: read %s from DB: %v", k, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "读取 WebSocket 配置失败"})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"enabled": values["websocket_enabled"] == "true",
		"path":    values["websocket_path"],
		"host":    values["websocket_host"],
	})
}

func (s *AdminServer) handleUpdateWebSocket(c *gin.Context) {
	var req struct {
		Enabled *bool   `json:"enabled"`
		Path    *string `json:"path"`
		Host    *string `json:"host"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的参数"})
		return
	}

	updates := map[string]string{}
	if req.Enabled != nil {
		updates["websocket_enabled"] = strconv.FormatBool(*req.Enabled)
	}
	if req.Path != nil {
		updates["websocket_path"] = *req.Path
	}
	if req.Host != nil {
		updates["websocket_host"] = *req.Host
	}
	if len(updates) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少参数"})
		return
	}

	if err := s.db.Transaction(func(tx *gorm.DB) error {
		for k, v := range updates {
			// 使用 Save（upsert）确保空字符串等零值也能被正确写入，
			// 避免 FirstOrCreate+Assign 对空值不生效导致 path/host 无法清空。
			if err := tx.Save(&database.Config{Key: k, Value: v}).Error; err != nil {
				return fmt.Errorf("save %s: %w", k, err)
			}
		}
		return nil
	}); err != nil {
		log.Errorf("websocket settings: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "WebSocket 配置保存失败"})
		return
	}

	// 同步内存状态，供订阅与分享链接生成使用
	if req.Enabled != nil {
		s.wsEnabled = *req.Enabled
	}
	if req.Path != nil {
		s.wsPath = *req.Path
	}

	c.JSON(http.StatusOK, gin.H{"message": "WebSocket 配置已保存"})
}

var publicSettingKeys = map[string]bool{
	"site_title": true, "clash_rules": true, "clash_rule_providers": true,
	"traffic_reset_day": true, "hysteria_enabled": true, "hysteria_port": true,
	"hysteria_up_mbps": true, "hysteria_down_mbps": true, "hysteria_masquerade_url": true,
	"reality_enabled": true, "reality_server_name": true, "reality_public_key": true,
	"reality_short_id": true, "tuic_enabled": true, "tuic_port": true,
	"tuic_congestion": true, "utls_fingerprint": true, "node_location": true,
	"clash_test_url": true, "sub_use_ws": true,
}

func (s *AdminServer) handleGetSettings(c *gin.Context) {
	var cfgs []database.Config
	// L-01: a failed read used to be indistinguishable from "no settings
	// stored", which makes the UI show defaults and silently overwrite real
	// values on the next save.
	if err := s.db.Where("`key` IN ?", publicSettingKeyList()).Find(&cfgs).Error; err != nil {
		log.Errorf("settings endpoint: read public settings: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取配置失败"})
		return
	}
	res := make(map[string]string, len(cfgs)+2)
	for _, v := range cfgs {
		res[v.Key] = v.Value
	}
	var adminUsername database.Config
	// L-01 (F-1): only a missing row may fall back to the config-file user.
	// A genuine query failure must surface as 500 instead of silently showing
	// the bootstrap username as if it were the stored one.
	res["admin_username"] = s.configUser
	switch err := s.db.Where("`key` = ?", "admin_username").First(&adminUsername).Error; {
	case err == nil:
		if adminUsername.Value != "" {
			res["admin_username"] = adminUsername.Value
		}
	case errors.Is(err, gorm.ErrRecordNotFound):
		// username never overridden through the panel, keep the config value
	default:
		log.Errorf("settings endpoint: read admin_username: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "读取配置失败"})
		return
	}
	res["is_node"] = strconv.FormatBool(s.isNode)
	c.JSON(http.StatusOK, res)
}

func publicSettingKeyList() []string {
	keys := make([]string, 0, len(publicSettingKeys))
	for key := range publicSettingKeys {
		keys = append(keys, key)
	}
	return keys
}

func (s *AdminServer) handleUpdateSettings(c *gin.Context) {
	var req map[string]string
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	// Validate and collect in one pass, collecting valid entries for the transaction.
	pairs := make([]database.Config, 0, len(req))
	for key, value := range req {
		if !publicSettingKeys[key] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "设置包含受保护或不支持的字段: " + key})
			return
		}
		// S-01: site_title is rendered in the admin UI and is also writable
		// through the node-rename path, which already runs validateNodeName.
		// Applying the same rule here keeps both writers consistent instead of
		// leaving one unchecked back door.
		if key == "site_title" && value != "" {
			if err := validateNodeName(value); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "站点标题无效: " + err.Error()})
				return
			}
		}
		pairs = append(pairs, database.Config{Key: key, Value: value})
	}
	// F-2: the per-key Save loop used to commit each row on its own, so a
	// failure halfway through left a partially applied settings set (e.g. a new
	// clash_rules without the matching rule_providers). One transaction makes
	// the update all-or-nothing.
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		for i := range pairs {
			if err := tx.Save(&pairs[i]).Error; err != nil {
				return fmt.Errorf("save setting %q: %w", pairs[i].Key, err)
			}
		}
		return nil
	}); err != nil {
		log.Errorf("settings endpoint: update settings: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "设置保存失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "设置已更新"})
}

func (s *AdminServer) handleUpdateAdmin(c *gin.Context) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效请求"})
		return
	}
	passwordChanged := req.Password != ""
	usernameChanged := req.Username != ""

	// Wrap username, password and JWT rotation in a single transaction.
	// If JWT rotation fails the password change rolls back, and vice versa.
	if usernameChanged || passwordChanged {
		tx := s.db.Begin()
		if tx.Error != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "开启管理员凭据事务失败"})
			return
		}
		if usernameChanged {
			if err := tx.Save(&database.Config{Key: "admin_username", Value: req.Username}).Error; err != nil {
				tx.Rollback()
				c.JSON(http.StatusInternalServerError, gin.H{"error": "管理员用户名保存失败"})
				return
			}
		}
		if passwordChanged {
			if err := database.SetAdminPassword(tx, req.Password); err != nil {
				tx.Rollback()
				c.JSON(http.StatusInternalServerError, gin.H{"error": "管理员密码保存失败"})
				return
			}
			newJWTSecret, err := database.RotateJWTSecret(tx)
			if err != nil {
				tx.Rollback()
				c.JSON(http.StatusInternalServerError, gin.H{"error": "会话密钥轮换失败"})
				return
			}
			if err := tx.Commit().Error; err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "提交凭据事务失败"})
				return
			}
			// Only update in-memory secrets after the transaction is
			// committed successfully. setJWTSecret also drops every tracked
			// session so old tokens cannot be replayed.
			s.setJWTSecret(newJWTSecret)
		} else {
			if err := tx.Commit().Error; err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": "提交凭据事务失败"})
				return
			}
		}
		s.invalidateAdminCache()
	}
	c.JSON(http.StatusOK, gin.H{"message": "管理员凭据已更新，请重新登录"})
}

func (s *AdminServer) verifyJWT(ts string) (*jwt.Token, error) {
	return jwt.Parse(ts, func(t *jwt.Token) (any, error) {
		if t.Method != jwt.SigningMethodHS256 {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return s.getJWTSecret(), nil
	})
}
