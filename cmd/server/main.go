// Command server starts the AI-Ledger HTTP API.
package main

import (
	"log"
	"os"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/subham/ai-ledger/internal/api"
	"github.com/subham/ai-ledger/internal/db"
	"github.com/subham/ai-ledger/internal/ledger"
)

func main() {
	cfg := db.Config{
		Host:     getEnv("DB_HOST", "localhost"),
		Port:     getEnvInt("DB_PORT", 5432),
		User:     getEnv("DB_USER", "postgres"),
		Password: getEnv("DB_PASSWORD", "postgres"),
		DBName:   getEnv("DB_NAME", "ai_ledger"),
		SSLMode:  getEnv("DB_SSLMODE", "disable"),
	}

	conn, err := db.Connect(cfg)
	if err != nil {
		log.Fatalf("failed to connect to database: %v", err)
	}
	defer conn.Close()

	if err := db.EnsureAuthSchema(conn); err != nil {
		log.Fatalf("failed to prepare auth schema: %v", err)
	}

	store := ledger.NewStore(conn)
	handler := api.NewHandler(store, conn)

	router := gin.Default()
	api.RegisterRoutes(router, handler)

	port := getEnv("PORT", "8080")
	log.Printf("AI-Ledger API listening on :%s", port)
	if err := router.Run(":" + port); err != nil {
		log.Fatalf("server error: %v", err)
	}
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}
