// Package project provides the legacy project lookups used by multipart assets and OpenAPI.
package project

import (
	"context"

	"backend/internal/domain/iam"
	"backend/internal/repo"
)

const ProjectImportAssetOwnerType = "projectApp"

type Service struct {
	projects *repo.ProjectRepo
	iam      *iam.Service
}

func New(ctx context.Context, iamSvc *iam.Service) *Service {
	return &Service{projects: repo.NewProjectRepo(ctx), iam: iamSvc}
}

func (s *Service) ListMembers(ctx context.Context, projectID int64) ([]repo.ProjectMember, error) {
	if _, err := s.projects.GetProject(ctx, projectID); err != nil {
		return nil, err
	}
	return s.projects.ListProjectMembers(ctx, projectID)
}

// CheckManage conceals project existence from non-owners.
func (s *Service) CheckManage(ctx context.Context, projectID, userID int64) error {
	project, err := s.projects.GetProject(ctx, projectID)
	if err != nil {
		return err
	}
	if project.OwnerUserID == userID || (s.iam != nil && s.iam.IsAdmin(ctx, userID)) {
		return nil
	}
	return repo.ErrNotFound
}
