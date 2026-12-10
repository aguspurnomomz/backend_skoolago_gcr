package upload

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"teach_partner_dev/database"
)

const (
	DefaultQuotaBytes   int64 = 1 << 30      // 1 GB per sekolah
	maxUploadBytes      int64 = 2 << 20      // batas keras 2 MB per file (client sudah kompres ke <= 500 KB)
	defaultReserveBytes int64 = 500 * 1024   // dipakai jika client tidak mengirim size_bytes
)

var (
	ErrQuotaExceeded = errors.New("kuota penyimpanan sekolah penuh")
	ErrFileTooLarge  = errors.New("ukuran file melebihi batas")
)

// *sql.DB dan *sql.Tx sama-sama memenuhi interface ini.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func schoolQuota(ctx context.Context, q rowQuerier, schoolID string) (int64, error) {
	var quota int64
	err := q.QueryRowContext(ctx,
		`SELECT quota_bytes FROM school_storage_quota WHERE school_id = $1::uuid`, schoolID,
	).Scan(&quota)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultQuotaBytes, nil
	}
	return quota, err
}

// Pemakaian = file ready + reservasi upload yang masih pending.
func schoolUsed(ctx context.Context, q rowQuerier, schoolID string) (int64, error) {
	var used int64
	err := q.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(size_bytes), 0)::bigint FROM media_library WHERE school_id = $1::uuid`, schoolID,
	).Scan(&used)
	return used, err
}

// =====================================================================
// GET /api/upload/storage-usage   (guru / admin sekolah)
// =====================================================================

func GetStorageUsage(c *gin.Context) {
	sid := currentSchoolID(c)
	if sid == "" {
		c.JSON(http.StatusOK, gin.H{"has_quota": false})
		return
	}
	ctx := c.Request.Context()
	quota, err := schoolQuota(ctx, database.DB, sid)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "gagal membaca kuota"})
		return
	}
	used, err := schoolUsed(ctx, database.DB, sid)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "gagal membaca pemakaian"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"has_quota":   true,
		"used_bytes":  used,
		"quota_bytes": quota,
	})
}

// =====================================================================
// SUPERADMIN — daftarkan di grup adminApi (middleware.AdminAuthMiddleware):
//   adminApi.GET("/storage", upload.ListSchoolStorage)
//   adminApi.PUT("/schools/:id/storage-quota", upload.SetSchoolStorageQuota)
// =====================================================================

// GET /api/superadmin/storage
// Pemakaian & kuota semua sekolah yang pernah upload atau punya kuota khusus.
// Nama sekolah tidak diambil di sini: gabungkan di frontend dengan data /schools.
func ListSchoolStorage(c *gin.Context) {
	rows, err := database.DB.QueryContext(c.Request.Context(), `
		SELECT school_id::text,
		       COALESCE(u.used, 0)::bigint,
		       COALESCE(q.quota_bytes, $1::bigint)
		  FROM (SELECT school_id FROM media_library WHERE school_id IS NOT NULL
		        UNION
		        SELECT school_id FROM school_storage_quota) s
		  LEFT JOIN (SELECT school_id, SUM(size_bytes) AS used
		               FROM media_library WHERE school_id IS NOT NULL
		              GROUP BY school_id) u USING (school_id)
		  LEFT JOIN school_storage_quota q USING (school_id)
		 ORDER BY COALESCE(u.used, 0) DESC`, DefaultQuotaBytes)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "gagal mengambil data penyimpanan"})
		return
	}
	defer rows.Close()

	type item struct {
		SchoolID   string `json:"school_id"`
		UsedBytes  int64  `json:"used_bytes"`
		QuotaBytes int64  `json:"quota_bytes"`
	}
	out := []item{}
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.SchoolID, &it.UsedBytes, &it.QuotaBytes); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "gagal membaca data penyimpanan"})
			return
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "gagal membaca data penyimpanan"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"default_quota_bytes": DefaultQuotaBytes, "items": out})
}

// PUT /api/superadmin/schools/:id/storage-quota   body: {"quota_mb": 5120}
func SetSchoolStorageQuota(c *gin.Context) {
	id := c.Param("id")
	if len(id) != 36 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "id sekolah tidak valid"})
		return
	}
	var req struct {
		QuotaMB int64 `json:"quota_mb"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.QuotaMB < 1 || req.QuotaMB > 1<<20 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "quota_mb harus antara 1 dan 1048576"})
		return
	}
	quota := req.QuotaMB * 1024 * 1024

	if _, err := database.DB.ExecContext(c.Request.Context(), `
		INSERT INTO school_storage_quota (school_id, quota_bytes)
		VALUES ($1::uuid, $2)
		ON CONFLICT (school_id) DO UPDATE
		   SET quota_bytes = EXCLUDED.quota_bytes, updated_at = now()`, id, quota); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "gagal menyimpan kuota"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"school_id": id, "quota_bytes": quota})
}
