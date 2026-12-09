package evidence

import (
	"github.com/jaykwok/artex/internal/testdb"
	"os"
	"testing"
)

func TestMain(m *testing.M) { os.Exit(testdb.Run(m)) }
