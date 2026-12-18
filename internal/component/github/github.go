// Copyright 2024 Red Hat, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	ghinstallation "github.com/bradleyfalzon/ghinstallation/v2"
	"github.com/google/go-github/v90/github"
	"golang.org/x/oauth2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	konfluxv1alpha1 "github.com/konflux-ci/application-api/api/konflux/v1alpha1"

	"github.com/konflux-ci/mintmaker/internal/component/base"
	"github.com/konflux-ci/mintmaker/internal/config"
	mmconst "github.com/konflux-ci/mintmaker/internal/constant"
	"github.com/konflux-ci/mintmaker/internal/utils"
)

//TODO: doc about only supporting GitHub with the installed GitHub App

var (
	ghAppInstallationsCache     *StaleAllowedCache
	ghAppInstallationInitOnce   sync.Once
	ghAppInstallationTokenCache TokenCache
	ghAppID                     int64
	ghAppPrivateKey             []byte
	ghUserID                    int64
	ghAppSlug                   string
)

type AppInstallation struct {
	InstallationID int64
	Repositories   []string
}

type Component struct {
	base.BaseComponent
	AppID         int64
	AppPrivateKey []byte
	client        client.Client
	ctx           context.Context
}

func getAppIDAndKey(ctx context.Context, client client.Client) (int64, []byte, error) {
	if ghAppID != 0 && ghAppPrivateKey != nil {
		return ghAppID, ghAppPrivateKey, nil
	}
	//Check if GitHub Application is used, if not then skip
	appSecret := corev1.Secret{}
	appSecretKey := types.NamespacedName{Namespace: "mintmaker", Name: "pipelines-as-code-secret"}
	if err := client.Get(ctx, appSecretKey, &appSecret); err != nil {
		return 0, nil, err
	}

	// validate content of the fields
	num, err := strconv.ParseInt(string(appSecret.Data["github-application-id"]), 10, 64)
	if err != nil {
		return 0, nil, fmt.Errorf("failed to parse GitHub APP ID: %w", err)
	}
	ghAppID = num
	ghAppPrivateKey = appSecret.Data["github-private-key"]
	return ghAppID, ghAppPrivateKey, nil
}

func NewComponent(ctx context.Context, comp *konfluxv1alpha1.Component, client client.Client, giturl string, versions []string) (*Component, error) {
	appID, appPrivateKey, err := getAppIDAndKey(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("failed to get GitHub APP ID and private key: %w", err)
	}
	// TODO: a helper to validate and parse the git url
	// The platform is chosen by NewGitComponent (from the hostname for GitHub),
	// not detected again here from the URL.
	host, err := utils.GetGitHost(giturl)
	if err != nil {
		return nil, err
	}
	repository, err := utils.GetGitPath(giturl)
	if err != nil {
		return nil, err
	}

	return &Component{
		BaseComponent: base.BaseComponent{
			Name:          comp.Name,
			Namespace:     comp.Namespace,
			Application:   comp.Annotations[mmconst.MintMakerConvertedApplicationAnnotation],
			Platform:      "github",
			Host:          host,
			GitURL:        giturl,
			Repository:    repository,
			Versions:      versions,
			OldCRDVersion: comp.Annotations[mmconst.MintMakerOldCRDAnnotation] == "true",
		},
		AppID:         appID,
		AppPrivateKey: appPrivateKey,
		client:        client,
		ctx:           ctx,
	}, nil
}

func (c *Component) GetBranches() ([]string, error) {
	if len(c.Versions) == 0 && c.OldCRDVersion {
		defaultBranch, err := c.getDefaultBranch()
		if err != nil {
			return []string{}, fmt.Errorf("component does not have a branch specified and failed to get default branch: %w", err)
		}
		return []string{defaultBranch}, nil
	}

	var branches []string
	client, err := c.getClient()
	if err != nil {
		return []string{}, fmt.Errorf("GetBranches: failed to get GitHub client: %w", err)
	}
	owner, repo, err := c.getOwnerAndRepo()
	if err != nil {
		return []string{}, fmt.Errorf("GetBranches: failed to get owner and repository: %w", err)
	}

	for _, version := range c.Versions {
		_, _, err := client.Repositories.GetBranch(context.Background(), owner, repo, version, 5)
		if err == nil {
			branches = append(branches, version)
		}
	}

	if len(branches) == 0 {
		return []string{}, fmt.Errorf("no versions found or all versions are tags (not branches)")
	}

	return branches, nil
}

func (c *Component) getInstallationID() (int64, error) {
	var installationID int64
	found := false

	appInstallations, err := c.getAppInstallations()
	if err != nil {
		return 0, err
	}

	for _, installation := range appInstallations {
		for _, repo := range installation.Repositories {
			repo = strings.TrimSuffix(strings.TrimPrefix(repo, "/"), "/")
			if repo == c.Repository {
				installationID = installation.InstallationID
				found = true
				break
			}
		}
		if found {
			break
		}
	}
	if !found {
		return 0, fmt.Errorf("repository %s not found in any GitHub App installation", c.Repository)
	}
	return installationID, nil
}

func (c *Component) GetToken() (string, error) {
	installationID, err := c.getInstallationID()
	if err != nil {
		return "", fmt.Errorf("failed to get installation ID: %w", err)
	}

	tokenKey := fmt.Sprintf("installation_%d", installationID)
	cfg := config.Get().GitHub
	if ghAppInstallationTokenCache.entries == nil {
		ghAppInstallationTokenCache.entries = make(map[string]TokenInfo)
	}

	// when token exists and within the threshold, a valid token is returned
	if tokenInfo, ok := ghAppInstallationTokenCache.Get(tokenKey); ok {
		return tokenInfo.Token, nil
	}
	// when token doesn't exist or not within the threshold, we generate a new token and update the cache
	itr, err := ghinstallation.New(
		http.DefaultTransport,
		c.AppID,
		installationID,
		c.AppPrivateKey,
	)
	if err != nil {
		return "", fmt.Errorf("error creating installation transport: %w", err)
	}
	token, err := itr.Token(context.Background())
	if err != nil {
		return "", fmt.Errorf("error getting installation token: %w", err)
	}
	tokenInfo := TokenInfo{
		Token: token, ExpiresAt: time.Now().Add(cfg.TokenTTL),
	}
	ghAppInstallationTokenCache.Set(tokenKey, tokenInfo)

	return tokenInfo.Token, nil
}

func (c *Component) getAppInstallations() ([]AppInstallation, error) {
	// Initialize the cache if it hasn't been initialized yet
	ghAppInstallationInitOnce.Do(func() {
		ghAppInstallationsCache = NewStaleAllowedCache(2*time.Hour, func() (interface{}, error) {
			return c.fetchAppInstallations()
		})
	})

	// Get from cache - this will block until initial data is loaded if this is the first access.
	// May return stale data if a background refresh is in progress, which is acceptable for
	// app installation data since it's not a hard requirement to process with real-time data.
	data, ok := ghAppInstallationsCache.Get("installations")
	if !ok {
		return nil, fmt.Errorf("failed to get GitHub app installations")
	}

	return data.([]AppInstallation), nil
}

// fetchAppInstallations fetches GitHub App installations and corresponding repositories
// in each installation
func (c *Component) fetchAppInstallations() ([]AppInstallation, error) {
	var appInstallations []AppInstallation

	itr, err := ghinstallation.NewAppsTransport(http.DefaultTransport, c.AppID, c.AppPrivateKey)
	if err != nil {
		return nil, err
	}

	client, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: itr}))
	if err != nil {
		return nil, fmt.Errorf("failed to create GitHub client: %w", err)
	}
	_, _, err = client.Apps.Get(context.Background(), "")
	if err != nil {
		return nil, fmt.Errorf("failed to load GitHub app metadata, %w", err)
	}

	opt := &github.RepositoryListByOrgOptions{
		ListOptions: github.ListOptions{PerPage: 100},
	}
	for {
		installations, resp, err := client.Apps.ListInstallations(context.Background(), &opt.ListOptions)
		if err != nil {
			if resp != nil && resp.Response != nil && resp.StatusCode != 0 {
				switch resp.StatusCode {
				case 401:
					return nil, fmt.Errorf("GitHub Application private key does not match Application ID")
				case 404:
					return nil, fmt.Errorf("GitHub Application with given ID does not exist")
				}
			}
			return nil, fmt.Errorf("error getting GitHub Application installations: %w", err)
		}
		for _, installation := range installations {
			appInstall := AppInstallation{
				InstallationID: installation.GetID(),
			}

			itr, err := ghinstallation.New(http.DefaultTransport, c.AppID, installation.GetID(), c.AppPrivateKey)
			if err != nil {
				return nil, fmt.Errorf("error creating installation transport: %w", err)
			}

			installationClient, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: itr}))
			if err != nil {
				return nil, fmt.Errorf("failed to create GitHub installation client: %w", err)
			}
			repoOpt := &github.ListOptions{PerPage: 100}
			for {
				repos, repoResp, err := installationClient.Apps.ListRepos(context.Background(), repoOpt)
				if err != nil {
					// If App is installed with insufficient permission, this ListRepos call
					// will return error, we should just skip checking this installation
					// TODO: error logging
					break
				}
				for _, repo := range repos.Repositories {
					appInstall.Repositories = append(appInstall.Repositories, repo.GetFullName())
				}
				if repoResp.NextPage == 0 {
					break
				}
				repoOpt.Page = repoResp.NextPage
			}
			appInstallations = append(appInstallations, appInstall)
		}
		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}

	return appInstallations, nil
}

func (c *Component) getDefaultBranch() (string, error) {

	client, err := c.getClient()
	if err != nil {
		return "", fmt.Errorf("failed to get GitHub client: %w", err)
	}
	owner, repo, err := c.getOwnerAndRepo()
	if err != nil {
		return "", fmt.Errorf("failed to get owner and repository: %w", err)
	}

	repositoryInfo, _, err := client.Repositories.Get(context.Background(), owner, repo)
	if err != nil {
		return "", fmt.Errorf("failed to get repository information: %w", err)
	}
	if repositoryInfo.DefaultBranch == nil {
		return "", fmt.Errorf("repository default branch is nil")
	}

	return *repositoryInfo.DefaultBranch, nil
}

func (c *Component) GetAPIEndpoint() string {
	return fmt.Sprintf("https://api.%s/", c.Host)
}

func (c *Component) getAppSlug() (string, error) {
	if ghAppSlug != "" {
		return ghAppSlug, nil
	}

	appID, appPrivateKey, err := getAppIDAndKey(c.ctx, c.client)
	if err != nil {
		return "", err
	}
	itr, err := ghinstallation.NewAppsTransport(http.DefaultTransport, appID, appPrivateKey)
	if err != nil {
		return "", err
	}

	client, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: itr}))
	if err != nil {
		return "", fmt.Errorf("failed to create GitHub client: %w", err)
	}
	app, _, err := client.Apps.Get(context.Background(), "")
	if err != nil {
		return "", fmt.Errorf("failed to load GitHub app metadata, %w", err)
	}

	ghAppSlug = app.GetSlug()
	return ghAppSlug, nil
}

func (c *Component) getUserId(username string) (int64, error) {
	if ghUserID != 0 {
		return ghUserID, nil
	}
	// No need to add auth here as User API is public
	client, err := github.NewClient()
	if err != nil {
		return 0, fmt.Errorf("failed to create GitHub client: %w", err)
	}

	user, _, err := client.Users.Get(context.Background(), username)
	if err != nil {
		return 0, fmt.Errorf("failed to get user information: %w", err)
	}

	ghUserID = user.GetID()
	return ghUserID, nil
}

func (c *Component) GetRenovateConfig(registrySecret *corev1.Secret, currentBranch string) (string, error) {
	baseConfig, err := c.GetRenovateBaseConfig(c.ctx, c.client)
	if err != nil {
		return "", err
	}

	// Add component-specific hostRules if registrySecret is provided
	if registrySecret != nil {
		hostRules, err := c.GetHostRules(c.ctx, registrySecret)
		if err == nil && len(hostRules) > 0 {
			baseConfig["hostRules"] = hostRules
		}
	}
	appSlug, err := c.getAppSlug()
	if err != nil {
		return "", err
	}
	botId, err := c.getUserId(appSlug + "[bot]")
	if err != nil {
		return "", err
	}

	baseConfig["gitAuthor"] = fmt.Sprintf("%s <%d+%s[bot]@users.noreply.github.com>", appSlug, botId, appSlug)
	baseConfig["username"] = fmt.Sprintf("%s[bot]", appSlug)
	baseConfig["platform"] = c.Platform
	baseConfig["endpoint"] = c.GetAPIEndpoint()

	// TODO: perhaps in the future let's validate all these values

	repo := map[string]interface{}{
		"baseBranchPatterns": []string{currentBranch},
		"repository":         c.Repository,
	}
	baseConfig["repositories"] = []interface{}{repo}
	updatedConfig, err := json.MarshalIndent(baseConfig, "", "  ")
	if err != nil {
		return "", err
	}
	return string(updatedConfig), nil
}

func (c *Component) getClient() (*github.Client, error) {
	token, err := c.GetToken()
	if err != nil {
		return nil, fmt.Errorf("failed to get GitHub token: %w", err)
	}
	ts := oauth2.StaticTokenSource(
		&oauth2.Token{AccessToken: token},
	)
	tc := oauth2.NewClient(context.Background(), ts)
	client, err := github.NewClient(github.WithHTTPClient(tc))
	if err != nil {
		return nil, fmt.Errorf("failed to create GitHub client: %w", err)
	}

	return client, nil
}

func (c *Component) getOwnerAndRepo() (string, string, error) {
	parts := strings.Split(c.Repository, "/")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid repository format: %s", c.Repository)
	}

	return parts[0], parts[1], nil
}
