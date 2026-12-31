package main

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/orchestrator"
	"github.com/ibrahiem9/software-factory-public/internal/reviewarchive"
)

func configureReviewArchive(srv *orchestrator.Server, db *sql.DB) error {
	token, path, actor := os.Getenv("FACTORY_REVIEW_TOKEN"), os.Getenv("FACTORY_REVIEW_POLICY_FILE"), os.Getenv("FACTORY_OPERATOR_ID")
	githubToken := os.Getenv("FACTORY_REVIEW_GITHUB_TOKEN")
	if token == "" && path == "" && githubToken == "" {
		return nil
	}
	if strings.TrimSpace(token) == "" || path == "" || strings.TrimSpace(actor) == "" {
		return errors.New("review archive requires FACTORY_REVIEW_TOKEN, FACTORY_REVIEW_POLICY_FILE and FACTORY_OPERATOR_ID")
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("review policy: %w", err)
	}
	defer f.Close()
	policy, err := reviewarchive.LoadPolicy(f)
	if err != nil {
		return fmt.Errorf("review policy: %w", err)
	}
	service := &reviewarchive.Service{DB: db, Policy: policy, Actor: actor}
	if githubToken != "" {
		if strings.TrimSpace(githubToken) == "" {
			return errors.New("invalid FACTORY_REVIEW_GITHUB_TOKEN")
		}
		service.Provider = gitprovider.NewGitHub("", githubToken, nil)
	}
	srv.FactoryReview = reviewarchive.Handler{Service: service, Token: token}
	return nil
}
