package database

import "testing"

// clearDBEnv blanks every variable ConfigFromEnv reads, so a test starts from the defaults whatever the shell holds.
func clearDBEnv(t *testing.T) {
	for _, k := range []string{"DB_HOST", "DB_SESSION_POOLER_PORT", "DB_USER", "DB_PASSWORD", "DB_NAME", "DB_SSL_MODE", TransactionPoolerPortEnv} {
		t.Setenv(k, "")
	}
}

func TestConfigFromEnvDefaultsToTheLocalDockerComposeDatabase(t *testing.T) {
	clearDBEnv(t)

	got := ConfigFromEnv()

	want := Config{Host: "localhost", Port: "5432", User: "postgres", Password: "postgres", DBName: "go_backend", SSLMode: "disable"}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestConfigFromEnvReadsEveryVariable(t *testing.T) {
	clearDBEnv(t)
	t.Setenv("DB_HOST", "h")
	t.Setenv("DB_SESSION_POOLER_PORT", "5432")
	t.Setenv("DB_USER", "u")
	t.Setenv("DB_PASSWORD", "p")
	t.Setenv("DB_NAME", "n")
	t.Setenv("DB_SSL_MODE", "require")
	t.Setenv(TransactionPoolerPortEnv, " 6543\n") // a pasted secret may carry whitespace

	got := ConfigFromEnv()

	want := Config{Host: "h", Port: "5432", User: "u", Password: "p", DBName: "n", SSLMode: "require", TransactionPoolerPort: "6543"}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestWithTransactionPoolerLeavesTheConfigAloneWhenNoPortIsSet(t *testing.T) {
	in := Config{Host: "h", Port: "5432"}

	out, transactionMode := withTransactionPooler(in)

	if transactionMode || out != in {
		t.Fatalf("got %+v transactionMode=%v, want the config unchanged and session mode", out, transactionMode)
	}
}

func TestWithTransactionPoolerSwitchesOnlyThePort(t *testing.T) {
	in := Config{Host: "h", Port: "5432", User: "u", TransactionPoolerPort: "6543"}

	out, transactionMode := withTransactionPooler(in)

	want := in
	want.Port = "6543"
	if !transactionMode || out != want {
		t.Fatalf("got %+v transactionMode=%v, want %+v and transaction mode", out, transactionMode, want)
	}
}
