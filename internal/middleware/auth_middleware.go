package middleware

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"teach_partner_dev/database"
)

func resolveActiveSchoolID(ctx context.Context, userID, userEmail string) string {
	if database.DB == nil || userID == "" {
		return ""
	}

	qCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	// 1. Cek apakah user adalah admin sekolah aktif
	var adminSchoolID sql.NullString
	err := database.DB.QueryRowContext(qCtx, `
		SELECT sa.school_id::text
		  FROM school_admins sa
		  LEFT JOIN schools s ON sa.school_id = s.id
		 WHERE (sa.id::text = $1 OR ($2 <> '' AND sa.email = $2))
		   AND sa.is_active = TRUE
		   AND (sa.school_id IS NULL OR COALESCE(s.is_active, false) = TRUE)
		 LIMIT 1
	`, userID, userEmail).Scan(&adminSchoolID)
	if err == nil && adminSchoolID.Valid && adminSchoolID.String != "" {
		return adminSchoolID.String
	}

	// 2. Fallback: cek keanggotaan aktif guru di sekolah
	var memberSchoolID sql.NullString
	err = database.DB.QueryRowContext(qCtx, `
		SELECT sm.school_id::text
		  FROM school_members sm
		  JOIN schools s ON sm.school_id = s.id
		 WHERE sm.user_id::text = $1
		   AND sm.is_active = TRUE
		   AND sm.left_at IS NULL
		   AND COALESCE(s.is_active, false) = TRUE
		 ORDER BY sm.created_at ASC NULLS LAST
		 LIMIT 1
	`, userID).Scan(&memberSchoolID)
	if err == nil && memberSchoolID.Valid && memberSchoolID.String != "" {
		return memberSchoolID.String
	}

	return ""
}

func AuthMiddleware() gin.HandlerFunc {
	k := mustJWKS()
	issuer := os.Getenv("SUPABASE_JWT_ISSUER")

	return func(c *gin.Context) {
		tokenString, ok := extractBearerToken(c.GetHeader("Authorization"))
		if !ok {
			unauthorized(c, ErrCodeMissingToken, "Token tidak ditemukan atau format salah")
			return
		}

		claims := &SupabaseClaims{}
		token, err := jwt.ParseWithClaims(
			tokenString,
			claims,
			k.Keyfunc,
			jwt.WithIssuer(issuer),
			jwt.WithAudience("authenticated"),
			jwt.WithExpirationRequired(),
		)
		if err != nil || !token.Valid {
			handleJWTError(c, err)
			return
		}

		if claims.Sub == "" {
			unauthorized(c, ErrCodeInvalidToken, "User ID tidak ditemukan dalam token")
			return
		}

		schoolID := resolveActiveSchoolID(c.Request.Context(), claims.Sub, claims.Email)

		c.Set("user_id", claims.Sub)
		c.Set("user_email", claims.Email)
		c.Set("school_id", schoolID)
		c.Next()
	}
}

// extractBearerToken mem-parse header "Authorization: Bearer <token>".
// Case-insensitive pada prefix "Bearer".
func extractBearerToken(header string) (string, bool) {
	if header == "" {
		return "", false
	}
	const prefix = "bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}
	token := strings.TrimSpace(header[len(prefix):])
	return token, token != ""
}

// handleJWTError memetakan error JWT ke response yang sesuai.
func handleJWTError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, jwt.ErrTokenExpired):
		unauthorized(c, ErrCodeTokenExpired, "Token telah kedaluwarsa")
	case errors.Is(err, jwt.ErrTokenNotValidYet):
		unauthorized(c, ErrCodeInvalidToken, "Token belum berlaku")
	case errors.Is(err, jwt.ErrTokenMalformed),
		errors.Is(err, jwt.ErrTokenSignatureInvalid),
		errors.Is(err, jwt.ErrTokenUnverifiable):
		unauthorized(c, ErrCodeInvalidToken, "Token tidak valid")
	default:
		// Log detail, tapi jangan bocor ke client
		if err != nil {
			log.Printf("[AUTH] JWT parse error: %v", err)
		}
		unauthorized(c, ErrCodeInvalidToken, "Token tidak valid atau kedaluwarsa")
	}
}

// pastikan net/http terpakai (untuk kompilasi); kalau tidak, hapus import.
var _ = http.StatusUnauthorized