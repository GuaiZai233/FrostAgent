package admincmd

import (
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"os"
	"slices"
	"strings"
	"unicode"
)

const AdminQQIDsEnv = "ADMIN_QQ_IDS"

// IsAdmin checks whether the given caller user ID is configured as an administrator
// in the ADMIN_QQ_IDS environment variable for the given runtime scope.
// An empty list means nobody has admin permission.
func IsAdmin(callerUserID string, scopes ...*runtimescope.Scope) bool {
	scope := runtimescope.First(scopes)
	rawIDs := ""
	if scope != nil {
		rawIDs = scope.Getenv(AdminQQIDsEnv)
	} else {
		rawIDs = os.Getenv(AdminQQIDsEnv)
	}
	return MatchesAdminQQIDs(callerUserID, rawIDs)
}

// MatchesAdminQQIDs checks membership in a list of configured administrator IDs.
func MatchesAdminQQIDs(callerUserID, rawIDs string) bool {
	callerUserID = strings.TrimSpace(callerUserID)
	if callerUserID == "" {
		return false
	}
	configuredIDs := strings.FieldsFunc(rawIDs, func(r rune) bool {
		return r == ',' || r == ';' || unicode.IsSpace(r)
	})
	return slices.Contains(configuredIDs, callerUserID)
}
