package config

import (
	"errors"
	"os"
	"regexp"
)

var positiveIntIDRe = regexp.MustCompile(`^[1-9]\d*$`)

// FibeOwnerContext captures credential owner and principal metadata from runtime environment variables.
// Runtime metadata identifies a credential; it never grants ownership.
type FibeOwnerContext struct {
	OwnerType            string // "Player" | "Team"
	OwnerID              string // positive integer string (exact, preserves 64-bit IDs)
	PrincipalType        string // "" | "Player" | "TeamServicePrincipal"
	PrincipalID          string
	AuthorizationVersion int // 0 (unset) | 1 | 2
}

// ReadFibeOwnerContext parses and validates FIBE owner context metadata from env.
// Returns (nil, nil) when neither FIBE_OWNER_TYPE nor FIBE_OWNER_ID is set.
func ReadFibeOwnerContext(env map[string]string) (*FibeOwnerContext, error) {
	ownerType := env["FIBE_OWNER_TYPE"]
	ownerID := env["FIBE_OWNER_ID"]
	if ownerType == "" && ownerID == "" {
		return nil, nil
	}
	if (ownerType != "Player" && ownerType != "Team") || ownerID == "" || !positiveIntIDRe.MatchString(ownerID) {
		return nil, errors.New("Invalid FIBE owner context")
	}

	principalType := env["FIBE_PRINCIPAL_TYPE"]
	principalID := env["FIBE_PRINCIPAL_ID"]
	if (principalType != "" || principalID != "") &&
		((principalType != "Player" && principalType != "TeamServicePrincipal") || principalID == "" || !positiveIntIDRe.MatchString(principalID)) {
		return nil, errors.New("Invalid FIBE principal context")
	}

	version := env["FIBE_AUTHORIZATION_VERSION"]
	authVer := 0
	if version != "" {
		switch version {
		case "1":
			authVer = 1
		case "2":
			authVer = 2
		default:
			return nil, errors.New("Invalid FIBE authorization version")
		}
	}

	return &FibeOwnerContext{
		OwnerType:            ownerType,
		OwnerID:              ownerID,
		PrincipalType:        principalType,
		PrincipalID:          principalID,
		AuthorizationVersion: authVer,
	}, nil
}

// ReadFibeOwnerContextFromEnv reads owner context metadata from the current process environment.
func ReadFibeOwnerContextFromEnv() (*FibeOwnerContext, error) {
	return ReadFibeOwnerContext(map[string]string{
		"FIBE_OWNER_TYPE":            os.Getenv("FIBE_OWNER_TYPE"),
		"FIBE_OWNER_ID":              os.Getenv("FIBE_OWNER_ID"),
		"FIBE_PRINCIPAL_TYPE":        os.Getenv("FIBE_PRINCIPAL_TYPE"),
		"FIBE_PRINCIPAL_ID":          os.Getenv("FIBE_PRINCIPAL_ID"),
		"FIBE_AUTHORIZATION_VERSION": os.Getenv("FIBE_AUTHORIZATION_VERSION"),
	})
}

// FibeOwnerProofHeaders returns the HTTP proof headers for a validated owner context,
// or an empty map when context is nil.
func FibeOwnerProofHeaders(ctx *FibeOwnerContext) map[string]string {
	if ctx == nil {
		return map[string]string{}
	}
	return map[string]string{
		"X-Fibe-Expected-Owner-Type": ctx.OwnerType,
		"X-Fibe-Expected-Owner-ID":   ctx.OwnerID,
	}
}
