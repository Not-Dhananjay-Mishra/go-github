package github

// ACreateRequest is the body for creating an A.
type ACreateRequest struct {
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
}

type AService struct{}

// Create creates an A.
//
//meta:operation POST /a/{a_id}
func (s *AService) Create(body ACreateRequest) {}
