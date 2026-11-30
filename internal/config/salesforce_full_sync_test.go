package config

import (
	"testing"
	"time"

	"github.com/spf13/viper"
)

// SALESFORCE_FULL_SYNC_RETRY_INTERVAL: padrão de 1h quando a variável não está definida.
func TestFullSyncRetryIntervalEnv(t *testing.T) {
	const key = "SALESFORCE_FULL_SYNC_RETRY_INTERVAL"

	t.Run("padrão 1h sem a variável", func(t *testing.T) {
		if got := getDuration(viper.New(), key, time.Hour); got != time.Hour {
			t.Errorf("padrão = %v, want 1h", got)
		}
	})

	t.Run("lê a variável", func(t *testing.T) {
		t.Setenv(key, "10m")
		if got := getDuration(viper.New(), key, time.Hour); got != 10*time.Minute {
			t.Errorf("lido = %v, want 10m", got)
		}
	})

	t.Run("valor inválido volta ao padrão", func(t *testing.T) {
		t.Setenv(key, "abc")
		if got := getDuration(viper.New(), key, time.Hour); got != time.Hour {
			t.Errorf("inválido = %v, want 1h", got)
		}
	})
}
