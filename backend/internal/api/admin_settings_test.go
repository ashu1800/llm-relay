package api

// 系统设置接口的 PG 集成测试（LLMRELAY_TEST_DSN 门控，与其余集成测试同一约定）。
//
// 这条用例钉住「系统设置」接口能在当前库表结构上跑通，并且 priced 计数
// 来自内置美元价格目录（pricing.BuiltinCatalog().PriceCount()），不再查询
// 任何数据库价格表 —— 旧实现曾因 SQL 查询已删除的单价列/表而整页 500。
//
// 为什么必须是真库：getSettings 的原生 SQL 有多条子查询，列/表名不存在
// 这类问题内存 fake 与编译期都不会发现。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"llm-relay/internal/config"
	"llm-relay/internal/model"
	"llm-relay/internal/pricing"
	"llm-relay/internal/store"
)

func TestGetSettingsSucceedsOnCurrentSchema(t *testing.T) {
	dsn := os.Getenv("LLMRELAY_TEST_DSN")
	if dsn == "" {
		t.Skip("未设置 LLMRELAY_TEST_DSN，跳过 PG 集成测试")
	}

	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("连测试库失败: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	// 按实体定义建表；不建 model_prices 表也能跑通：priced 只来自内置目录。
	if err := db.AutoMigrate(
		&model.Channel{}, &model.ChannelModel{},
		&model.APIKey{}, &model.RequestLog{}, &model.RequestPayload{},
	); err != nil {
		t.Fatalf("建表失败: %v", err)
	}

	st, err := store.OpenByDSN(dsn)
	if err != nil {
		t.Fatalf("建 store 失败: %v", err)
	}

	s := &Server{deps: &Deps{Store: st, Config: &config.Config{}}}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerSettingsRoutes(r.Group("/api/admin"), s)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/admin/settings", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/settings: code=%d body=%s", w.Code, w.Body.String())
	}

	var resp struct {
		Counts struct {
			Priced int64 `json:"priced"`
			Models int64 `json:"models"`
		} `json:"counts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	// 口径是内置美元价格目录中带有效价格的条目数，必须精确相等；
	// 若有人改回查数据库价格表，这个断言会立刻失败。
	want := int64(pricing.BuiltinCatalog().PriceCount())
	if want < 1 {
		t.Fatal("内置价格目录应至少有一条有效价格")
	}
	if resp.Counts.Priced != want {
		t.Fatalf("priced 应等于内置目录有效条目数 %d，实际 %d", want, resp.Counts.Priced)
	}
}
