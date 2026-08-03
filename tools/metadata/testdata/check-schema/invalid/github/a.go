package github

// ACreateRequest has an extra field not in the schema.
type ACreateRequest struct {
	Name  string `json:"name"`
	Extra string `json:"extra"` // extra field: not in schema
}

// BCreateRequest is missing a field that is in the schema.
type BCreateRequest struct {
	// title is in the schema but missing here
}

// CCreateRequest has a required field incorrectly tagged omitempty.
type CCreateRequest struct {
	Label string `json:"label,omitempty"` // required field should not have omitempty
}

// DCreateRequest has an optional field missing omitempty.
type DCreateRequest struct {
	Body string `json:"body"` // optional field should have omitempty
}

type AService struct{}
type BService struct{}
type CService struct{}
type DService struct{}

// Create creates an A.
//
//meta:operation POST /a/{a_id}
func (s *AService) Create(body ACreateRequest) {}

// Create creates a B.
//
//meta:operation POST /b/{b_id}
func (s *BService) Create(body BCreateRequest) {}

// Create creates a C.
//
//meta:operation POST /c/{c_id}
func (s *CService) Create(body CCreateRequest) {}

// Create creates a D.
//
//meta:operation POST /d/{d_id}
func (s *DService) Create(body DCreateRequest) {}
