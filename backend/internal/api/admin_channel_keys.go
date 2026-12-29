package api

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"llm-relay/internal/model"
	"llm-relay/internal/secure"
)

type channelKeyPayload struct {
	Protocol *string          `json:"protocol"`
	ID       uint             `json:"id"`
	Name     *string          `json:"name"`
	APIKey   string           `json:"api_key"`
	NoAuth   bool             `json:"no_auth"`
	Enabled  *bool            `json:"enabled"`
	Priority *int             `json:"priority"`
	Models   model.StringList `json:"models"`
}

type channelInputError string

func (e channelInputError) Error() string { return string(e) }
func writeChannelError(c *gin.Context, err error) {
	var input channelInputError
	if errors.As(err, &input) {
		writeUpstreamError(c, 400, input.Error(), "invalid_request_error")
		return
	}
	writeUpdateError(c, err)
}

func (s *Server) channelKeyResponse(k model.ChannelKey) gin.H {
	left, _ := s.deps.State.InKeyCooldown(k.ID, time.Now())
	return gin.H{"id": k.ID, "channel_id": k.ChannelID, "name": k.Name, "protocol": k.Protocol, "api_key_hint": k.APIKeyHint, "no_auth": k.APIKeyEnc == "", "enabled": k.Enabled, "priority": k.Priority, "models": k.Models, "cooldown_ms": left.Milliseconds(), "created_at": k.CreatedAt, "updated_at": k.UpdatedAt}
}

func (s *Server) listChannelKeys(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	var keys []model.ChannelKey
	db := s.deps.Store.DB()
	if err := db.Select("id").First(&model.Channel{}, id).Error; err != nil {
		writeUpdateError(c, err)
		return
	}
	if err := db.Where("channel_id = ?", id).Order("priority, id").Find(&keys).Error; err != nil {
		writeInternalError(c, err)
		return
	}
	items := make([]gin.H, 0, len(keys))
	for _, k := range keys {
		items = append(items, s.channelKeyResponse(k))
	}
	c.JSON(200, gin.H{"items": items, "total": len(items)})
}

// 所有模型范围和密钥变更都先锁渠道行，避免两个并发删除同时通过最后一把校验。
func lockChannel(tx *gorm.DB, id uint) error {
	return tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").First(&model.Channel{}, id).Error
}

func (s *Server) mutateChannelKey(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	var kid uint64
	var err error
	if c.Request.Method != http.MethodPost {
		kid, err = strconv.ParseUint(c.Param("key_id"), 10, 63)
		if err != nil || kid == 0 {
			writeChannelError(c, channelInputError("密钥 ID 无效"))
			return
		}
	}
	var p channelKeyPayload
	if c.Request.Method != http.MethodDelete {
		if err = c.ShouldBindJSON(&p); err != nil || (p.ID != 0 && p.ID != uint(kid)) {
			writeChannelError(c, channelInputError("请求格式或密钥 ID 无效"))
			return
		}
		p.ID = uint(kid)
	}
	var result model.ChannelKey
	var reset []uint
	err = s.deps.Store.DB().Transaction(func(tx *gorm.DB) error {
		if err := lockChannel(tx, id); err != nil {
			return err
		}
		var keys []model.ChannelKey
		if err := tx.Where("channel_id = ?", id).Order("id").Find(&keys).Error; err != nil {
			return err
		}
		var payload []channelKeyPayload
		target := -1
		for _, k := range keys {
			if k.ID == uint(kid) {
				target = len(payload)
				if c.Request.Method != http.MethodDelete {
					payload = append(payload, p)
				}
				continue
			}
			payload = append(payload, channelKeyPayload{ID: k.ID})
		}
		if kid == 0 {
			target = len(payload)
			payload = append(payload, p)
		} else if target < 0 {
			return gorm.ErrRecordNotFound
		}
		rows, err := s.saveChannelKeys(tx, id, keys, payload, &reset)
		if err != nil {
			return err
		}
		if c.Request.Method != http.MethodDelete {
			result = rows[target]
		}
		return nil
	})
	if err != nil {
		writeChannelError(c, err)
		return
	}
	s.resetKeyCooldowns(reset)
	if c.Request.Method == http.MethodDelete {
		c.JSON(200, gin.H{"deleted": true})
		return
	}
	c.JSON(200, s.channelKeyResponse(result))
}

func (s *Server) resetKeyCooldowns(ids []uint) {
	if s.deps.State != nil {
		for _, id := range ids {
			s.deps.State.ClearKeyCooldown(id)
			s.deps.State.NoteKeySuccess(id)
		}
	}
}

// 渠道整表、旧版单密钥及只修改模型列表的入口共用同一份校验。
// legacyProto 只在用旧版单密钥 api_key 语法新建默认密钥时兜底使用（非空时）；
// 已存在的密钥在只改模型范围或部分字段时保留其自身协议。
func (s *Server) syncChannelKeys(tx *gorm.DB, id uint, payload *[]channelKeyPayload, legacy, legacyProto string, reset *[]uint) error {
	var keys []model.ChannelKey
	if err := tx.Where("channel_id = ?", id).Order("priority,id").Find(&keys).Error; err != nil {
		return err
	}
	legacy = strings.TrimSpace(legacy)
	legacyProto = strings.TrimSpace(legacyProto)
	legacyProtoPtr := func() *string {
		if legacyProto == "" {
			return nil
		}
		p := legacyProto
		return &p
	}
	var items []channelKeyPayload
	switch {
	case payload != nil:
		if legacy != "" {
			return channelInputError("不能同时提交 api_key 和 keys")
		}
		items = *payload
	case len(keys) == 0:
		if legacy == "" {
			return channelInputError("渠道缺少凭据，请添加密钥或显式选择免密")
		}
		name := "默认密钥"
		items = []channelKeyPayload{{Name: &name, APIKey: legacy, Protocol: legacyProtoPtr(), Models: model.StringList{}}}
	case legacy != "":
		if len(keys) != 1 {
			return channelInputError("渠道有多把密钥，请指定要修改的密钥")
		}
		items = []channelKeyPayload{{ID: keys[0].ID, APIKey: legacy, Protocol: legacyProtoPtr()}}
	default:
		for _, k := range keys {
			items = append(items, channelKeyPayload{ID: k.ID})
		}
	}
	_, err := s.saveChannelKeys(tx, id, keys, items, reset)
	return err
}

func (s *Server) buildChannelKey(k model.ChannelKey, p channelKeyPayload, allowed map[string]bool) (model.ChannelKey, error) {
	if p.Name != nil {
		k.Name = strings.TrimSpace(*p.Name)
	}
	if k.Name == "" || utf8.RuneCountInString(k.Name) > 64 {
		return k, channelInputError("密钥名称须为 1–64 个字符")
	}
	if p.Protocol != nil {
		k.Protocol = strings.TrimSpace(*p.Protocol)
	}
	// 协议由每把上游密钥显式指定，不再允许空串「跟随渠道」。
	// 已存在的密钥若传入 protocol="" 也一律拒绝（客户端必须先读取再改）。
	if !model.ValidChannelKeyProtocol(k.Protocol) {
		if strings.TrimSpace(k.Protocol) == "" {
			return k, channelInputError("请为密钥选择上游协议")
		}
		return k, channelInputError("不支持的密钥上游协议")
	}
	if p.Enabled != nil {
		k.Enabled = *p.Enabled
	}
	if p.Priority != nil {
		k.Priority = *p.Priority
	}
	if k.Priority < 0 || k.Priority > 9999 {
		return k, channelInputError("密钥优先级须为 0–9999")
	}
	raw := strings.TrimSpace(p.APIKey)
	switch {
	case p.NoAuth && raw != "":
		return k, channelInputError("免密模式不能同时填写 API Key")
	case p.NoAuth:
		k.APIKeyEnc = ""
		k.APIKeyHint = ""
	case raw != "":
		if len(raw) > 1508 || strings.ContainsAny(raw, "\r\n") {
			return k, channelInputError("API Key 过长或包含换行")
		}
		enc, err := s.deps.Cipher.Encrypt(raw)
		if err != nil {
			return k, err
		}
		k.APIKeyEnc = enc
		k.APIKeyHint = secure.MaskKey(raw)
	case k.ID == 0:
		return k, channelInputError("请填写新密钥的 API Key 或显式选择免密")
	}
	// 未传 models 保持原范围；删除部分模型时只收窄，不把失去最后一个模型解释为全部。
	scope := p.Models
	if scope == nil {
		if k.ID == 0 || k.Models == nil {
			return k, channelInputError("密钥模型范围缺失，请显式重新指定")
		}
		scope = k.Models
	}
	k.Models = model.StringList{}
	seen := map[string]bool{}
	for _, m := range scope {
		m = strings.TrimSpace(m)
		if !allowed[m] {
			if p.Models == nil {
				continue
			}
			return k, channelInputError(fmt.Sprintf("密钥「%s」引用了不存在的模型 %s", k.Name, m))
		}
		if !seen[m] {
			seen[m] = true
			k.Models = append(k.Models, m)
		}
	}
	if len(scope) > 0 && len(k.Models) == 0 {
		return k, channelInputError(fmt.Sprintf("密钥「%s」已没有对应模型，请重新分配范围或删除密钥", k.Name))
	}
	return k, nil
}

func (s *Server) saveChannelKeys(tx *gorm.DB, id uint, old []model.ChannelKey, payload []channelKeyPayload, reset *[]uint) ([]model.ChannelKey, error) {
	if len(payload) == 0 {
		return nil, channelInputError("至少需要一把渠道密钥")
	}
	var names []string
	if err := tx.Model(&model.ChannelModel{}).Where("channel_id = ?", id).Pluck("public_name", &names).Error; err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for _, name := range names {
		allowed[name] = true
	}
	byID := map[uint]model.ChannelKey{}
	for _, k := range old {
		byID[k.ID] = k
	}
	keep := map[uint]bool{}
	seen := map[string]bool{}
	enabled := false
	rows := make([]model.ChannelKey, 0, len(payload))
	for _, p := range payload {
		k := model.ChannelKey{ChannelID: id, Enabled: true}
		if p.ID != 0 {
			if keep[p.ID] || byID[p.ID].ID == 0 {
				return nil, channelInputError("密钥 ID 重复或不属于当前渠道，请刷新后重试")
			}
			k = byID[p.ID]
			keep[p.ID] = true
		}
		k, err := s.buildChannelKey(k, p, allowed)
		if err != nil {
			return nil, err
		}
		if seen[k.Name] {
			return nil, channelInputError("密钥名称重复：" + k.Name)
		}
		seen[k.Name] = true
		enabled = enabled || k.Enabled
		rows = append(rows, k)
	}
	if !enabled {
		return nil, channelInputError("请至少保留一把启用的密钥，暂停整个渠道请停用渠道")
	}
	for _, k := range old {
		if !keep[k.ID] {
			if err := tx.Delete(&k).Error; err != nil {
				return nil, err
			}
			if reset != nil {
				*reset = append(*reset, k.ID)
			}
		}
	}
	// 先释放变更的名称，允许同一事务互换名称；保留真实 ID、创建时间和未变更凭据的冷却。
	for _, k := range rows {
		if k.ID != 0 && byID[k.ID].Name != k.Name {
			if err := tx.Model(&k).UpdateColumn("name", gorm.Expr("'~' || gen_random_uuid()::text")).Error; err != nil {
				return nil, err
			}
		}
	}
	for i := range rows {
		k := &rows[i]
		if k.ID == 0 {
			if err := tx.Create(k).Error; err != nil {
				return nil, err
			}
			continue
		}
		prev := byID[k.ID]
		if k.APIKeyEnc != prev.APIKeyEnc || k.Protocol != prev.Protocol {
			if reset != nil {
				*reset = append(*reset, k.ID)
			}
		} else if k.Name == prev.Name && k.Enabled == prev.Enabled && k.Priority == prev.Priority && slices.Equal(k.Models, prev.Models) {
			continue
		}
		if err := tx.Model(k).Select("Name", "Protocol", "APIKeyEnc", "APIKeyHint", "Enabled", "Priority", "Models", "UpdatedAt").Updates(k).Error; err != nil {
			return nil, err
		}
	}
	return rows, nil
}
