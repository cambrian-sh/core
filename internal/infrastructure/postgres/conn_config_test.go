package postgres

import (
	"testing"
	"time"

	"github.com/cambrian-sh/core/internal/config"
)

// CAMBR-DF210: the kernel lock is taken on the database the pool serves, so both
// start from one description of it.
func TestKernelConnConfig_TargetsTheConfiguredDatabase(t *testing.T) {
	cfg := &config.Config{}
	cfg.Database.Host, cfg.Database.Port = "db.example", "6543"
	cfg.Database.User, cfg.Database.Password, cfg.Database.DBName = "kern", "pw", "cambrian_x"
	cc, err := KernelConnConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if cc.Host != "db.example" || cc.Port != 6543 || cc.User != "kern" || cc.Password != "pw" || cc.Database != "cambrian_x" {
		t.Fatalf("conn config = %s:%d user %s db %s; want the configured database", cc.Host, cc.Port, cc.User, cc.Database)
	}
	if cc.ConnectTimeout != 10*time.Second {
		t.Fatalf("connect timeout = %s, want the pool's 10s bound", cc.ConnectTimeout)
	}
	if cc.TLSConfig != nil {
		t.Fatal("sslmode=disable: the lock connection must match the pool's, which has no TLS")
	}
}

func TestKernelConnConfig_RefusesABadPort(t *testing.T) {
	cfg := &config.Config{}
	cfg.Database.Host, cfg.Database.Port, cfg.Database.DBName = "h", "not-a-port", "d"
	if _, err := KernelConnConfig(cfg); err == nil {
		t.Fatal("an unparsable port must fail the boot, not fall back")
	}
}
