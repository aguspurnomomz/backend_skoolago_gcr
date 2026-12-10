package upload

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"

	"teach_partner_dev/database"
)

// KONFIGURASI R2 — memakai env yang SAMA dengan upload.go:
// R2_ACCOUNT_ID, R2_ACCESS_KEY_ID, R2_SECRET_ACCESS_KEY,
// R2_BUCKET_NAME, R2_PUBLIC_URL.
// Tidak perlu inisialisasi di main.go: client dibuat otomatis saat pertama dipakai.

var (
	r2Once   sync.Once
	r2Client *s3.Client
	r2Err    error
)

func mediaBucket() string { return os.Getenv("R2_BUCKET_NAME") }

func getR2(ctx context.Context) (*s3.Client, error) {
	r2Once.Do(func() {
		accountID := os.Getenv("R2_ACCOUNT_ID")
		accessKeyID := os.Getenv("R2_ACCESS_KEY_ID")
		secretAccessKey := os.Getenv("R2_SECRET_ACCESS_KEY")
		if accountID == "" || accessKeyID == "" || secretAccessKey == "" || mediaBucket() == "" {
			r2Err = fmt.Errorf("konfigurasi R2 belum lengkap")
			return
		}
		cfg, err := config.LoadDefaultConfig(context.Background(),
			config.WithCredentialsProvider(
				credentials.NewStaticCredentialsProvider(accessKeyID, secretAccessKey, ""),
			),
			config.WithRegion("auto"),
		)
		if err != nil {
			r2Err = fmt.Errorf("gagal load config R2: %w", err)
			return
		}
		r2Client = s3.NewFromConfig(cfg, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(fmt.Sprintf("https://%s.r2.cloudflarestorage.com", accountID))
		})
	})
	return r2Client, r2Err
}

// ADAPTER — membaca user dari context yang diisi AuthMiddleware.
// Cara baca disamakan dengan PresignedURL (nilainya bisa string / Stringer).
func ctxString(c *gin.Context, key string) string {
	v, ok := c.Get(key)
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case fmt.Stringer:
		return t.String()
	default:
		return fmt.Sprintf("%v", t)
	}
}

func currentUserID(c *gin.Context) string { return ctxString(c, "user_id") }
func currentSchoolID(c *gin.Context) string { return ctxString(c, "school_id") }

// =====================================================================
// Dipakai oleh handler PresignedURL yang sudah ada.
// Panggil SETELAH object_key dibuat, SEBELUM presigned URL dikirim:
//
//   err := RegisterPending(ctx, currentUserID(c), currentSchoolID(c), objectKey, sizeBytes)
//   // err == ErrQuotaExceeded -> 413, ErrFileTooLarge -> 413, lainnya -> 500
//
// declaredSize = ukuran file (hasil kompres) yang dikirim client. Ukuran ini
// langsung "dipesan" di kuota sekolah; ukuran asli dicek ulang di ConfirmUpload.
// =====================================================================

func RegisterPending(ctx context.Context, ownerID, schoolID, objectKey string, declaredSize int64) error {
	if declaredSize > maxUploadBytes {
		return ErrFileTooLarge
	}
	if declaredSize <= 0 {
		declaredSize = defaultReserveBytes
	}

	const insertSQL = `
		INSERT INTO media_library (owner_id, school_id, object_key, size_bytes, status)
		VALUES ($1::uuid, NULLIF($2, '')::uuid, $3, $4, 'pending')
		ON CONFLICT (object_key) DO NOTHING`

	// Tanpa school_id: tidak bisa dihitung ke kuota sekolah mana pun.
	if schoolID == "" {
		_, err := database.DB.ExecContext(ctx, insertSQL, ownerID, schoolID, objectKey, declaredSize)
		return err
	}

	tx, err := database.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Kunci per sekolah supaya cek kuota + insert atomik (tidak race antar request).
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, schoolID); err != nil {
		return err
	}
	quota, err := schoolQuota(ctx, tx, schoolID)
	if err != nil {
		return err
	}
	used, err := schoolUsed(ctx, tx, schoolID)
	if err != nil {
		return err
	}
	if used+declaredSize > quota {
		return ErrQuotaExceeded
	}
	if _, err := tx.ExecContext(ctx, insertSQL, ownerID, schoolID, objectKey, declaredSize); err != nil {
		return err
	}
	return tx.Commit()
}

// Response
type imageItem struct {
	ID           string    `json:"id"`
	ObjectKey    string    `json:"object_key"`
	URL          string    `json:"url"`
	OriginalName string    `json:"original_name"`
	SizeBytes    int64     `json:"size_bytes"`
	CreatedAt    time.Time `json:"created_at"`
	IsOwner      bool      `json:"is_owner"`
}

func publicURL(key string) string {
	base := strings.TrimRight(os.Getenv("R2_PUBLIC_URL"), "/")
	return base + "/" + strings.TrimLeft(key, "/")
}

// POST /api/upload/images/confirm
// Dipanggil frontend setelah PUT ke R2 sukses. Idempotent.
func ConfirmUpload(c *gin.Context) {
	uid := currentUserID(c)
	var req struct {
		ObjectKey    string `json:"object_key" binding:"required"`
		OriginalName string `json:"original_name"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "object_key wajib diisi"})
		return
	}

	r2, err := getR2(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "konfigurasi storage belum lengkap"})
		return
	}

	// Pastikan file benar-benar ada di R2 dan ambil ukuran aslinya.
	head, err := r2.HeadObject(c.Request.Context(), &s3.HeadObjectInput{
		Bucket: aws.String(mediaBucket()),
		Key:    aws.String(req.ObjectKey),
	})
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "file belum ada di storage"})
		return
	}
	size := int64(0)
	if head.ContentLength != nil {
		size = *head.ContentLength
	}

	// Ukuran asli melebihi, hapus file (hanya jika memang milik user ini).
	if size > maxUploadBytes {
		res, derr := database.DB.ExecContext(c.Request.Context(),
			`DELETE FROM media_library WHERE object_key = $1 AND owner_id = $2::uuid`, req.ObjectKey, uid)
		if derr == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				_, _ = r2.DeleteObject(c.Request.Context(), &s3.DeleteObjectInput{
					Bucket: aws.String(mediaBucket()),
					Key:    aws.String(req.ObjectKey),
				})
			}
		}
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "ukuran file melebihi batas"})
		return
	}

	name := req.OriginalName
	if len(name) > 200 {
		name = name[:200]
	}

	var it imageItem
	err = database.DB.QueryRowContext(c.Request.Context(), `
		UPDATE media_library
		   SET status = 'ready', size_bytes = $3,
		       original_name = NULLIF($4, ''), confirmed_at = now()
		 WHERE object_key = $1 AND owner_id = $2::uuid
		RETURNING id::text, object_key, COALESCE(original_name, ''), size_bytes, created_at`,
		req.ObjectKey, uid, size, name,
	).Scan(&it.ID, &it.ObjectKey, &it.OriginalName, &it.SizeBytes, &it.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusForbidden, gin.H{"error": "upload tidak ditemukan"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "gagal menyimpan data gambar"})
		return
	}

	it.URL = publicURL(it.ObjectKey)
	it.IsOwner = true
	c.JSON(http.StatusOK, it)
}

// GET /api/upload/images?scope=mine|school&q=&page=1&limit=24
func ListImages(c *gin.Context) {
	uid := currentUserID(c)
	scope := c.DefaultQuery("scope", "mine")
	q := strings.TrimSpace(c.Query("q"))

	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "24"))
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 60 {
		limit = 24
	}

	where := []string{"status = 'ready'"}
	args := []any{}
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(args))))
	}

	switch scope {
	case "school":
		sid := currentSchoolID(c)
		if sid == "" {
			c.JSON(http.StatusOK, gin.H{"items": []imageItem{}, "has_more": false})
			return
		}
		add("school_id = ?::uuid", sid)
	default:
		add("owner_id = ?::uuid", uid)
	}
	if q != "" {
		add("original_name ILIKE '%' || ? || '%'", q)
	}

	args = append(args, uid, limit+1, (page-1)*limit)
	n := len(args)
	query := fmt.Sprintf(`
		SELECT id::text, object_key, COALESCE(original_name, ''), size_bytes,
		       created_at, (owner_id::text = $%d) AS is_owner
		  FROM media_library
		 WHERE %s
		 ORDER BY created_at DESC
		 LIMIT $%d OFFSET $%d`,
		n-2, strings.Join(where, " AND "), n-1, n)

	rows, err := database.DB.QueryContext(c.Request.Context(), query, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "gagal mengambil daftar gambar"})
		return
	}
	defer rows.Close()

	items := make([]imageItem, 0, limit)
	for rows.Next() {
		var it imageItem
		if err := rows.Scan(&it.ID, &it.ObjectKey, &it.OriginalName, &it.SizeBytes, &it.CreatedAt, &it.IsOwner); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "gagal membaca data gambar"})
			return
		}
		it.URL = publicURL(it.ObjectKey)
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "gagal membaca daftar gambar"})
		return
	}

	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "has_more": hasMore})
}


// DELETE /api/upload/images/:id
// hanya pemilik, dan hanya jika gambar tidak dipakai soal.
var imageUsageChecks = []struct {
	Table   string
	Columns []string
}{
	{"exam_questions", []string{"question_text", "explanation", "answer_key", "options"}},
	// {"personal_exam_questions", []string{"question_text", "explanation", "answer_key", "options"}},
}

func imageInUse(ctx context.Context, objectKey string) (bool, error) {
	for _, t := range imageUsageChecks {
		conds := make([]string, len(t.Columns))
		for i, col := range t.Columns {
			conds[i] = fmt.Sprintf("strpos(COALESCE(%s::text, ''), $1) > 0", col)
		}
		var used bool
		err := database.DB.QueryRowContext(ctx, fmt.Sprintf(
			"SELECT EXISTS (SELECT 1 FROM %s WHERE %s)", t.Table, strings.Join(conds, " OR ")),
			objectKey).Scan(&used)
		if err != nil {
			return false, err
		}
		if used {
			return true, nil
		}
	}
	return false, nil
}

func DeleteImage(c *gin.Context) {
	uid := currentUserID(c)
	id := c.Param("id")
	if len(id) != 36 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "id tidak valid"})
		return
	}
	ctx := c.Request.Context()

	var key, owner string
	err := database.DB.QueryRowContext(ctx,
		`SELECT object_key, owner_id::text FROM media_library WHERE id = $1::uuid`, id,
	).Scan(&key, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "gambar tidak ditemukan"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "gagal membaca data gambar"})
		return
	}

	if owner != uid {
		c.JSON(http.StatusForbidden, gin.H{"error": "kamu hanya bisa menghapus gambar yang kamu upload sendiri"})
		return
	}

	used, err := imageInUse(ctx, key)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "gagal memeriksa pemakaian gambar"})
		return
	}
	if used {
		c.JSON(http.StatusConflict, gin.H{
			"error":  "gambar masih dipakai di soal. Hapus dari soal terlebih dahulu.",
			"in_use": true,
		})
		return
	}

	r2, err := getR2(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "konfigurasi storage belum lengkap"})
		return
	}

	// Hapus di R2 dulu; kalau gagal, baris DB dipertahankan supaya bisa dicoba lagi.
	if _, err := r2.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(mediaBucket()),
		Key:    aws.String(key),
	}); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "gagal menghapus file di storage"})
		return
	}
	if _, err := database.DB.ExecContext(ctx, `DELETE FROM media_library WHERE id = $1::uuid`, id); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "file terhapus, tapi data gagal dibersihkan"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"deleted": true})
}

// =====================================================================
// Pembersihan upload yang tidak pernah dikonfirmasi (tab ditutup,
// upload gagal di tengah jalan). Jalankan berkala, misalnya tiap jam:
//
//   go func() {
//       t := time.NewTicker(time.Hour)
//       for range t.C { upload.CleanupStalePending(context.Background(), 2*time.Hour) }
//   }()
// =====================================================================

func CleanupStalePending(ctx context.Context, olderThan time.Duration) (int, error) {
	rows, err := database.DB.QueryContext(ctx, `
		SELECT id::text, object_key FROM media_library
		 WHERE status = 'pending' AND created_at < now() - ($1::bigint * interval '1 second')
		 LIMIT 200`, int64(olderThan.Seconds()))
	if err != nil {
		return 0, err
	}
	type row struct{ id, key string }
	var stale []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.key); err != nil {
			rows.Close()
			return 0, err
		}
		stale = append(stale, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	r2, err := getR2(ctx)
	if err != nil {
		return 0, err
	}

	deleted := 0
	for _, r := range stale {
		if _, err := r2.DeleteObject(ctx, &s3.DeleteObjectInput{
			Bucket: aws.String(mediaBucket()), Key: aws.String(r.key),
		}); err != nil {
			continue
		}
		if _, err := database.DB.ExecContext(ctx, `DELETE FROM media_library WHERE id = $1::uuid`, r.id); err == nil {
			deleted++
		}
	}
	return deleted, nil
}
