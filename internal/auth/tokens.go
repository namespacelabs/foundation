// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/moby/sys/atomicwriter"
	"github.com/spf13/pflag"
	"namespacelabs.dev/foundation/internal/console"
	"namespacelabs.dev/foundation/internal/fnerrors"
	"namespacelabs.dev/foundation/internal/providers/nscloud/metadata"
	"namespacelabs.dev/foundation/internal/runtime/rtypes"
	"namespacelabs.dev/foundation/internal/workspace/dirs"
	"namespacelabs.dev/integrations/api"
	"namespacelabs.dev/integrations/auth"
	"namespacelabs.dev/integrations/auth/workloadidentity"
)

const (
	GithubJWTAudience = "nscloud.dev/inline-token"

	defaultTokenLoc = "token.json"
	tokenCacheLoc   = "token.cache"
)

var Workspace string
var Keychain string
var impersonatingTenantID string

func SetupFlags(flags *pflag.FlagSet) {
	flags.StringVar(&Workspace, "workspace", "", "Select a workspace log in to.")
	flags.StringVar(&Keychain, "keychain", "", "Use the specified token keychain.")
	flags.StringVar(&impersonatingTenantID, "impersonate", "", "Tenant ID to impersonate")

	_ = flags.MarkHidden("workspace")
	_ = flags.MarkHidden("impersonate")
}

func tokenLoc() string {
	if Workspace == "" {
		return defaultTokenLoc
	}

	return fmt.Sprintf("token_%s.json", Workspace)
}

type IssueShortTermFunc func(context.Context, *Token, time.Duration) (string, error)

type Token struct {
	path string

	ReIssue IssueShortTermFunc

	StoredToken

	revokable      bool // Set for revocable tokens that are validated server-side
	workloadSource *workloadidentity.TokenSource
}

var _ api.RequestAuthenticator = (*Token)(nil)

func NewWorkloadToken(src *workloadidentity.TokenSource) *Token {
	return &Token{workloadSource: src}
}

func (t *Token) IsSessionToken() bool { return t.SessionToken != "" }

func (t *Token) IsDPoP() bool { return t.workloadSource != nil }

func (t *Token) ExpiresAt(ctx context.Context) (time.Time, bool, error) {
	if t.revokable || t.workloadSource != nil {
		return time.Time{}, false, nil
	}

	claims, err := t.Claims(ctx)
	if err != nil {
		return time.Time{}, false, err
	}

	return claims.ExpiresAt.Time, true, nil
}

func (t *Token) Claims(ctx context.Context) (*auth.TokenClaims, error) {
	if t.workloadSource != nil {
		tok, err := t.workloadSource.IssueToken(ctx, 0, false)
		if err != nil {
			return nil, err
		}

		return extractClaims(tok)
	}

	if t.SessionToken != "" {
		return extractClaims(t.SessionToken)
	}

	return extractClaims(t.TenantToken)
}

func (t *Token) PreferredRegion(ctx context.Context) (string, error) {
	if t.revokable {
		return "", nil
	}

	claims, err := t.Claims(ctx)
	if err != nil {
		return "", err
	}

	if claims.WorkloadRegion != "" {
		return claims.WorkloadRegion, nil
	}

	if claims.PrimaryRegion != "" {
		return claims.PrimaryRegion, nil
	}

	return "", nil
}

func extractClaims(token string) (*auth.TokenClaims, error) {
	claims, err := auth.ExtractClaims(token)
	if err != nil {
		if errors.Is(err, auth.ErrNotLoggedIn) {
			return nil, fnerrors.ReauthError("not logged in")
		}

		return nil, err
	}

	return claims, nil
}

func (t *Token) AuthenticateRequest(ctx context.Context, minDur time.Duration, force bool, binding api.RequestAuthBinding) (api.RequestAuthHeaders, error) {
	if t.workloadSource != nil {
		return t.workloadSource.AuthenticateRequest(ctx, minDur, force, binding)
	}

	tok, err := t.IssueToken(ctx, minDur, force)
	if err != nil {
		return api.RequestAuthHeaders{}, err
	}

	return api.RequestAuthHeaders{
		Authorization: "Bearer " + tok,
	}, nil
}

func (t *Token) IssueToken(ctx context.Context, minDur time.Duration, skipCache bool) (string, error) {
	if t.workloadSource != nil {
		return t.workloadSource.IssueToken(ctx, minDur, skipCache)
	}

	// Revocable tokens are validated server-side, just return them
	if t.revokable {
		fmt.Fprintf(console.Debug(ctx), "Re-using revocable token (server-side validation)...\n")
		return t.TenantToken, nil
	}

	if t.TenantToken != "" && !skipCache {
		claims, err := extractClaims(t.TenantToken)
		if err != nil {
			return "", err
		}

		if claims != nil {
			if claims.VerifyExpiresAt(time.Now().Add(minDur), true) {
				fmt.Fprintf(console.Debug(ctx), "Existing tenant token meets minimum duration %v, re-using...\n", minDur)

				return t.TenantToken, nil
			}
		}
	}

	if t.ReIssue == nil {
		return "", fnerrors.ReauthError("tenant token is expired, and can't re-issue a new one")
	}

	if skipCache {
		return t.ReIssue(ctx, t, minDur)
	}

	if t.path != "" {
		cachePath := tokenCachePath(t.path)
		cacheContents, err := os.ReadFile(cachePath)
		if err != nil {
			if !os.IsNotExist(err) {
				return "", err
			}
		} else {
			claims, err := extractClaims(string(cacheContents))
			if err != nil {
				fmt.Fprintf(console.Debug(ctx), "Ignoring invalid cached tenant token: %v\n", err)
			} else if claims != nil {
				sessionClaims, err := t.Claims(ctx)
				if err != nil {
					return "", err
				}

				if claims.TenantID == sessionClaims.TenantID {
					fmt.Fprintf(console.Debug(ctx), "Re-loaded tenant token from cache (expires at %v).\n", claims.ExpiresAt.Time)

					if claims.VerifyExpiresAt(time.Now().Add(minDur), true) {
						return string(cacheContents), nil
					}
				}
			}
		}
	}

	dur := min(2*minDur, 8*time.Hour)

	newToken, err := t.ReIssue(ctx, t, dur)
	if err == nil && t.path != "" {
		cachePath := tokenCachePath(t.path)
		if err := atomicwriter.WriteFile(cachePath, []byte(newToken), 0600); err != nil {
			fmt.Fprintf(console.Warnings(ctx), "Failed to write token cache: %v\n", err)
		}
	}

	return newToken, err
}

type IssueCertFunc func(context.Context, string, string) (string, error)

func (t *Token) ExchangeForSessionClientCert(ctx context.Context, publicKeyPem string, issueFromSession IssueCertFunc) (string, error) {
	if t.SessionToken == "" {
		return "", fnerrors.Newf("ExchangeForSessionClientCert called on a token which is not a session token")
	}

	return issueFromSession(ctx, t.SessionToken, publicKeyPem)
}

// tokenCachePath returns the location of the derived tenant-token cache that
// sits next to the given token file.
func tokenCachePath(tokenPath string) string {
	return filepath.Join(filepath.Dir(tokenPath), tokenCacheLoc)
}

// invalidateTokenCache removes the derived tenant-token cache that sits next to
// the given token file, if it exists. A missing cache is not an error.
func invalidateTokenCache(tokenPath string) error {
	if err := os.Remove(tokenCachePath(tokenPath)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	return nil
}

func StoreTenantToken(token string) error {
	return StoreToken(StoredToken{TenantToken: token})
}

type StoredToken struct {
	TenantToken  string `json:"bearer_token,omitempty"`
	SessionToken string `json:"session_token,omitempty"`
}

// TODO: remove when legacy token.json format is not used anymore.
func (t *StoredToken) UnmarshalJSON(data []byte) error {
	var migrateToken struct {
		BearerToken  string `json:"bearer_token,omitempty"`
		SessionToken string `json:"session_token,omitempty"`
		TenantToken  string `json:"tenant_token,omitempty"`
	}

	if err := json.Unmarshal(data, &migrateToken); err != nil {
		return err
	}

	t.TenantToken = migrateToken.BearerToken
	t.SessionToken = migrateToken.SessionToken
	if migrateToken.TenantToken != "" {
		t.TenantToken = migrateToken.TenantToken
	}

	return nil
}

func StoreToken(token StoredToken) error {
	data, err := json.Marshal(token)
	if err != nil {
		return err
	}

	configDir, err := dirs.Ensure(dirs.Config())
	if err != nil {
		return err
	}

	p := filepath.Join(configDir, tokenLoc())
	if Keychain != "" {
		p, err = keychainPath(configDir)
		if err != nil {
			return err
		}

		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			return err
		}
	}

	if err := atomicwriter.WriteFile(p, data, 0600); err != nil {
		return fnerrors.Newf("failed to write token data: %w", err)
	}

	// A freshly stored session/tenant token may carry different permissions
	// than before (e.g. after a role change, switching workspace, or logging
	// in as a different identity), so any tenant token previously derived from
	// the old credentials and cached next to it is now stale.
	if err := invalidateTokenCache(p); err != nil {
		return fnerrors.Newf("failed to invalidate token cache: %w", err)
	}

	return nil
}

func DeleteStoredToken() error {
	dir, err := dirs.Config()
	if err != nil {
		return err
	}

	conf := filepath.Join(dir, tokenLoc())

	// Always drop the derived tenant-token cache, even when the token file
	// itself is already gone, so a stale token can't outlive logout.
	if err := invalidateTokenCache(conf); err != nil {
		return err
	}

	if _, err := os.Stat(conf); err == nil {
		return os.Remove(conf)
	}

	return nil
}

func HasKeychain() bool {
	return Keychain != ""
}

func IsImpersonatingTenant() bool {
	return impersonatingTenantID != ""
}

var validKeychainName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

func keychainPath(configDir string) (string, error) {
	if len(Keychain) == 0 || len(Keychain) > 63 || !validKeychainName.MatchString(Keychain) {
		return "", fnerrors.New("invalid keychain name: must be 1-63 lowercase alphanumeric characters or hyphens, and cannot start or end with a hyphen")
	}

	return filepath.Join(configDir, "keychain", Keychain+".json"), nil
}

func loadWorkspaceToken(ctx context.Context, issue IssueShortTermFunc, target time.Time) (*Token, error) {
	dir, err := dirs.Config()
	if err != nil {
		return nil, err
	}

	p := filepath.Join(dir, tokenLoc())
	if Keychain != "" {
		p, err = keychainPath(dir)
		if err != nil {
			return nil, err
		}
	}

	token, err := LoadTokenFromPath(ctx, issue, p, target)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fnerrors.ReauthError("not logged in")
		}

		return nil, err
	}

	return token, nil
}

func LoadTokenFromPath(ctx context.Context, issue IssueShortTermFunc, path string, validAt time.Time) (*Token, error) {
	fmt.Fprintf(console.Debug(ctx), "Loading credentials from %q...\n", path)

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	token := &Token{path: path, ReIssue: issue}
	if err := json.Unmarshal(data, &token.StoredToken); err != nil {
		fmt.Fprintf(console.Debug(ctx), "failed to unmarshal cached tenant token: %v\n", err)
		return nil, fnerrors.ReauthError("not logged in")
	}

	// Revocable tokens (nsrt_ prefix) are validated server-side, skip local checks
	if strings.HasPrefix(token.TenantToken, "nsrt_") {
		fmt.Fprintf(console.Debug(ctx), "Using revocable token (server-side validation)\n")
		token.revokable = true
		return token, nil
	}

	claims, err := token.Claims(ctx)
	if err != nil {
		return nil, err
	}

	if !claims.VerifyExpiresAt(validAt, true) {
		if token.SessionToken != "" {
			return nil, fnerrors.ReauthError("session expired")
		}

		if strings.HasPrefix(token.TenantToken, "nscw_") {
			return nil, fnerrors.InternalError("workload token expired")
		}

		return nil, fnerrors.ReauthError("login token expired")
	}

	fmt.Fprintf(console.Debug(ctx), "Credentials valid until %v.\n", claims.ExpiresAt.Time)

	return token, nil
}

func LoadTenantToken(ctx context.Context, issue IssueShortTermFunc) (*Token, error) {
	return loadWorkspaceToken(ctx, issue, time.Now())
}

type tenantTokenBinaryRequest struct {
	TenantID string `json:"tenant_id"`
}

type ResolvedTenantToken struct {
	BearerToken string     `json:"bearer_token"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
}

type tenantTokenBinaryCacheKey struct {
	path     string
	tenantID string
}

var tenantTokenBinaryCache = struct {
	sync.Mutex
	tokens map[tenantTokenBinaryCacheKey]ResolvedTenantToken
}{tokens: map[tenantTokenBinaryCacheKey]ResolvedTenantToken{}}

func LoadTokenFromBinary(ctx context.Context) (*Token, error) {
	binary := "nsc-credential-helper"
	if custom := os.Getenv("NSC_CREDENTIAL_HELPER"); custom != "" {
		binary = custom
	}
	path, err := exec.LookPath(binary)
	if err != nil {
		return nil, err
	}

	cacheKey := tenantTokenBinaryCacheKey{path: path, tenantID: impersonatingTenantID}
	tenantTokenBinaryCache.Lock()
	defer tenantTokenBinaryCache.Unlock()

	if cached, ok := tenantTokenBinaryCache.tokens[cacheKey]; ok {
		if cached.ExpiresAt.After(time.Now()) {
			return &Token{StoredToken: StoredToken{TenantToken: cached.BearerToken}}, nil
		}
		delete(tenantTokenBinaryCache.tokens, cacheKey)
	}

	input, err := json.Marshal(tenantTokenBinaryRequest{TenantID: impersonatingTenantID})
	if err != nil {
		return nil, err
	}

	resolved, err := runTokenBinary(ctx, rtypes.StdIO(ctx), input, path, "impersonate")
	if err != nil {
		return nil, err
	}
	if resolved.ExpiresAt != nil && resolved.ExpiresAt.After(time.Now()) {
		tenantTokenBinaryCache.tokens[cacheKey] = resolved
	}

	return &Token{StoredToken: StoredToken{TenantToken: resolved.BearerToken}}, nil
}

func EnsureTokenValidAt(ctx context.Context, issue IssueShortTermFunc, target time.Time) error {
	_, err := loadWorkspaceToken(ctx, issue, target)
	return err
}

func FetchTokenFromSpec(ctx context.Context, issue IssueShortTermFunc, spec string) (*Token, error) {
	t, err := metadata.FetchTokenFromSpec(ctx, spec)
	if err != nil {
		return nil, err
	}

	return &Token{StoredToken: StoredToken{TenantToken: t}, ReIssue: issue}, nil
}

var workloadTokenSourceCache = struct {
	mu      sync.Mutex
	sources map[string]*workloadidentity.TokenSource
}{sources: map[string]*workloadidentity.TokenSource{}}

func LoadWorkloadToken(ctx context.Context, specifiedTokenPath string) (*Token, bool, error) {
	metadataPath, err := resolveWorkloadMetadataPath(specifiedTokenPath)
	if err != nil {
		return nil, false, err
	}

	md, err := workloadidentity.ReadMetadataFile(metadataPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}

		return nil, false, fmt.Errorf("read instance metadata %s: %w", metadataPath, err)
	}

	switch md.WorkloadAuthMode {
	case "", workloadidentity.WorkloadAuthModeStatic:
		return nil, false, nil
	case workloadidentity.WorkloadAuthModeDPoP:
		endpoint := strings.TrimSpace(os.Getenv(workloadidentity.EndpointEnvVar))
		if endpoint == "" {
			endpoint = md.HostControlEndpoint
		}
		if endpoint == "" {
			endpoint, err = workloadidentity.DiscoverEndpointWithOptions(ctx, workloadidentity.DiscoverOptions{
				MetadataPath: metadataPath,
			})
			if err != nil {
				return nil, false, fmt.Errorf("discover workload identity endpoint: %w", err)
			}
		}

		src, err := cachedWorkloadTokenSource(endpoint)
		if err != nil {
			return nil, false, err
		}

		fmt.Fprintf(console.Debug(ctx), "Using workload identity DPoP endpoint %q.\n", endpoint)
		return NewWorkloadToken(src), true, nil
	default:
		return nil, false, fmt.Errorf("unsupported workload_auth_mode %q", md.WorkloadAuthMode)
	}
}

func resolveWorkloadMetadataPath(specifiedTokenPath string) (string, error) {
	if envMetadata := strings.TrimSpace(os.Getenv(workloadidentity.MetadataFileEnvVar)); envMetadata != "" {
		return envMetadata, nil
	}

	if specifiedTokenPath != "" {
		return filepath.Join(filepath.Dir(specifiedTokenPath), "metadata.json"), nil
	}

	return metadata.MetadataFile()
}

func cachedWorkloadTokenSource(endpoint string) (*workloadidentity.TokenSource, error) {
	workloadTokenSourceCache.mu.Lock()
	defer workloadTokenSourceCache.mu.Unlock()

	if src, ok := workloadTokenSourceCache.sources[endpoint]; ok {
		return src, nil
	}

	client, err := workloadidentity.DialEndpoint(context.Background(), endpoint)
	if err != nil {
		return nil, fmt.Errorf("dial workload identity endpoint %s: %w", endpoint, err)
	}

	src := client.TokenSource(workloadidentity.DefaultAudience)
	workloadTokenSourceCache.sources[endpoint] = src
	return src, nil
}

func runTokenBinary(ctx context.Context, io rtypes.IO, input []byte, command string, args ...string) (ResolvedTenantToken, error) {
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stderr = io.Stderr

	output, err := cmd.Output()
	if err != nil {
		return ResolvedTenantToken{}, err
	}

	var token ResolvedTenantToken
	if err := json.Unmarshal(output, &token); err != nil {
		return ResolvedTenantToken{}, err
	}
	if token.BearerToken == "" {
		return ResolvedTenantToken{}, fnerrors.New("credential helper returned an empty bearer_token")
	}

	return token, nil
}
