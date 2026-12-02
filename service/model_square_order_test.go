package service

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// useModelSquareOrderDatabase exercises the real quota_data aggregation. The
// optional server DSNs must point to an isolated database without quota_data.
func useModelSquareOrderDatabase(t *testing.T, dialect common.DatabaseType) *gorm.DB {
	t.Helper()
	var driver gorm.Dialector
	switch dialect {
	case common.DatabaseTypeSQLite:
		driver = sqlite.Open(filepath.Join(t.TempDir(), "model-order.db"))
	case common.DatabaseTypeMySQL:
		dsn := os.Getenv("TEST_MYSQL_DSN")
		if dsn == "" {
			t.Skip("TEST_MYSQL_DSN is not configured")
		}
		driver = mysql.Open(dsn)
	case common.DatabaseTypePostgreSQL:
		dsn := os.Getenv("TEST_POSTGRES_DSN")
		if dsn == "" {
			t.Skip("TEST_POSTGRES_DSN is not configured")
		}
		driver = postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
	default:
		t.Fatalf("unsupported test dialect %q", dialect)
	}
	database, err := gorm.Open(driver, &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { assert.NoError(t, sqlDB.Close()) })
	// This query reads only quota_data; create its complete schema explicitly
	// rather than depending on another test's database or initialization order.
	require.False(t, database.Migrator().HasTable(&model.QuotaData{}), "use an isolated database without quota_data")
	require.NoError(t, database.AutoMigrate(&model.QuotaData{}))
	t.Cleanup(func() { assert.NoError(t, database.Migrator().DropTable(&model.QuotaData{})) })
	var version string
	versionQuery := "SELECT version()"
	if dialect == common.DatabaseTypeSQLite {
		versionQuery = "SELECT sqlite_version()"
	}
	require.NoError(t, database.Raw(versionQuery).Scan(&version).Error)
	t.Logf("model square database: %s %s", dialect, version)

	previousDB := model.DB
	previousDialect := common.MainDatabaseType()
	previousOrder := *operation_setting.GetModelSquareSetting()
	previousDataExport := common.DataExportEnabled
	previousCache := modelUsageCache
	model.DB = database
	common.SetMainDatabaseType(dialect)
	modelUsageCache = map[int]modelUsageCacheItem{}
	t.Cleanup(func() {
		model.DB = previousDB
		common.SetMainDatabaseType(previousDialect)
		*operation_setting.GetModelSquareSetting() = previousOrder
		common.DataExportEnabled = previousDataExport
		modelUsageCache = previousCache
	})
	return database
}

func TestBuildModelSquareOrder(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			database := useModelSquareOrderDatabase(t, dialect)
			hourAgo := time.Now().Add(-time.Hour).Unix()
			require.NoError(t, database.Create(&[]model.QuotaData{
				{ModelName: "gamma", CreatedAt: hourAgo, Count: 5, TokenUsed: 900},
				// Ties with gamma: byte order puts upper case first.
				{ModelName: "Kappa", CreatedAt: hourAgo, Count: 5, TokenUsed: 900},
				{ModelName: "beta", CreatedAt: hourAgo, Count: 9, TokenUsed: 100},
				{ModelName: "beta", CreatedAt: hourAgo - 3600, Count: 1, TokenUsed: 50},
				// Per-call models can have requests without tokens.
				{ModelName: "delta", CreatedAt: hourAgo, Count: 3},
				{ModelName: "alpha", CreatedAt: hourAgo - 10*24*3600, Count: 99, TokenUsed: 9999},
				{ModelName: "retired", CreatedAt: hourAgo, Count: 50, TokenUsed: 5000},
			}).Error)
			pricing := []model.Pricing{{ModelName: "alpha"}, {ModelName: "beta"}, {ModelName: "delta"}, {ModelName: "gamma"}, {ModelName: "Kappa"}, {ModelName: "zeta"}}
			requests := []string{"beta", "Kappa", "gamma", "delta"}
			tokens := []string{"Kappa", "gamma", "beta"}

			for _, tc := range []struct {
				name       string
				setting    operation_setting.ModelSquareSetting
				dataExport bool
				want       ModelSquareOrder
			}{
				{
					name:       "no config keeps name order",
					setting:    operation_setting.ModelSquareSetting{SortMode: "manual", SortMetric: "tokens", SortDays: 7, SortModels: []string{}},
					dataExport: true,
					want:       ModelSquareOrder{Recommended: []string{}, Requests: requests, Tokens: tokens},
				},
				{
					name:       "manual drops unlisted and repeated names",
					setting:    operation_setting.ModelSquareSetting{SortMode: "manual", SortMetric: "tokens", SortDays: 7, SortModels: []string{"zeta", "retired", "alpha", "zeta"}},
					dataExport: true,
					want:       ModelSquareOrder{Recommended: []string{"zeta", "alpha"}, Requests: requests, Tokens: tokens},
				},
				{
					name:       "most requests",
					setting:    operation_setting.ModelSquareSetting{SortMode: "usage", SortMetric: "requests", SortDays: 7},
					dataExport: true,
					want:       ModelSquareOrder{Recommended: requests, Requests: requests, Tokens: tokens},
				},
				{
					name:       "most tokens leaves models without tokens to the name tail",
					setting:    operation_setting.ModelSquareSetting{SortMode: "usage", SortMetric: "tokens", SortDays: 7},
					dataExport: true,
					want:       ModelSquareOrder{Recommended: tokens, Requests: requests, Tokens: tokens},
				},
				{
					name:       "pinned models come before the most used",
					setting:    operation_setting.ModelSquareSetting{SortMode: "mixed", SortMetric: "tokens", SortDays: 7, SortModels: []string{"delta", "retired", "beta"}},
					dataExport: true,
					want:       ModelSquareOrder{Recommended: []string{"delta", "beta", "Kappa", "gamma"}, Requests: requests, Tokens: tokens},
				},
				{
					name:       "longer period counts older usage",
					setting:    operation_setting.ModelSquareSetting{SortMode: "usage", SortMetric: "tokens", SortDays: 30},
					dataExport: true,
					want:       ModelSquareOrder{Recommended: []string{"alpha", "Kappa", "gamma", "beta"}, Requests: []string{"alpha", "beta", "Kappa", "gamma", "delta"}, Tokens: []string{"alpha", "Kappa", "gamma", "beta"}},
				},
				{
					name:    "without dashboard data usage sorts fall back to names",
					setting: operation_setting.ModelSquareSetting{SortMode: "mixed", SortMetric: "requests", SortDays: 7, SortModels: []string{"gamma"}},
					want:    ModelSquareOrder{Recommended: []string{"gamma"}, Requests: []string{}, Tokens: []string{}},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					*operation_setting.GetModelSquareSetting() = tc.setting
					common.DataExportEnabled = tc.dataExport
					modelUsageCache = map[int]modelUsageCacheItem{}

					assert.Equal(t, tc.want, BuildModelSquareOrder(pricing))
				})
			}

			// The public model square gets names only, never usage figures.
			*operation_setting.GetModelSquareSetting() = operation_setting.ModelSquareSetting{SortMode: "usage", SortMetric: "requests", SortDays: 7}
			common.DataExportEnabled = true
			encoded, err := common.Marshal(BuildModelSquareOrder(pricing))
			require.NoError(t, err)
			assert.JSONEq(t, `{"recommended":["beta","Kappa","gamma","delta"],"requests":["beta","Kappa","gamma","delta"],"tokens":["Kappa","gamma","beta"]}`, string(encoded))
		})
	}
}

func TestModelSquareOrderKeepsConfigurationSnapshotDuringQuery(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			db := useModelSquareOrderDatabase(t, dialect)
			common.DataExportEnabled = true
			now := time.Now().Unix()
			require.NoError(t, db.Create(&[]model.QuotaData{
				{ModelName: "alpha", CreatedAt: now - 3600, Count: 1, TokenUsed: 900},
				{ModelName: "beta", CreatedAt: now - 3600, Count: 10, TokenUsed: 100},
				{ModelName: "gamma", CreatedAt: now - 10*86400, Count: 99, TokenUsed: 20},
			}).Error)
			pricing := []model.Pricing{{ModelName: "alpha"}, {ModelName: "beta"}, {ModelName: "gamma"}}
			for _, tc := range []struct {
				name                  string
				before, after         operation_setting.ModelSquareSetting
				wantBefore, wantAfter []string
			}{
				{
					name:       "period and metric",
					before:     operation_setting.ModelSquareSetting{SortMode: "usage", SortMetric: "tokens", SortDays: 7},
					after:      operation_setting.ModelSquareSetting{SortMode: "usage", SortMetric: "requests", SortDays: 30},
					wantBefore: []string{"alpha", "beta"},
					wantAfter:  []string{"gamma", "beta", "alpha"},
				},
				{
					name:       "pinned list backing array",
					before:     operation_setting.ModelSquareSetting{SortMode: "mixed", SortMetric: "tokens", SortDays: 7, SortModels: []string{"gamma"}},
					after:      operation_setting.ModelSquareSetting{SortMode: "mixed", SortMetric: "tokens", SortDays: 7, SortModels: []string{"beta"}},
					wantBefore: []string{"gamma", "alpha", "beta"},
					wantAfter:  []string{"beta", "alpha"},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					*operation_setting.GetModelSquareSetting() = tc.before
					modelUsageCache = map[int]modelUsageCacheItem{}
					// Publish after SQL has selected the old time window. Reloading
					// JSON may reuse the existing slice's backing array as well.
					encoded, err := common.Marshal(tc.after)
					require.NoError(t, err)
					const callback = "test:publish-model-square-options-after-query"
					require.NoError(t, db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
						if tx.Statement.Table != "quota_data" {
							return
						}
						common.OptionMapRWMutex.Lock()
						err := common.Unmarshal(encoded, operation_setting.GetModelSquareSetting())
						common.OptionMapRWMutex.Unlock()
						require.NoError(t, err)
					}))
					t.Cleanup(func() { assert.NoError(t, db.Callback().Query().Remove(callback)) })
					assert.Equal(t, tc.wantBefore, BuildModelSquareOrder(pricing).Recommended,
						"an in-flight response must use the complete original configuration")
					assert.Equal(t, tc.wantAfter, BuildModelSquareOrder(pricing).Recommended,
						"the next response must use the complete newly published configuration")
				})
			}
		})
	}
}
