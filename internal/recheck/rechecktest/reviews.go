// Package rechecktest stands in for the part of an API server that answers
// SelfSubjectAccessReviews, for the tests of everything that asks one.
package rechecktest

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/client-go/kubernetes/scheme"
)

// Path is where the API server answers SelfSubjectAccessReviews.
const Path = "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews"

// Review is a question the API server was asked, and the token it came with.
type Review struct {
	Token string
	authorizationv1.ResourceAttributes
}

// Reviews answers SelfSubjectAccessReviews. The zero value allows everything.
type Reviews struct {
	mu      sync.Mutex
	asked   []Review
	answer  func(Review) authorizationv1.SubjectAccessReviewStatus
	instead http.HandlerFunc
}

// Allow makes allows decide from now on.
func (s *Reviews) Allow(allows func(Review) bool) {
	s.Answer(func(r Review) authorizationv1.SubjectAccessReviewStatus {
		return authorizationv1.SubjectAccessReviewStatus{Allowed: allows(r)}
	})
}

// Answer has answer give the whole status of each review from now on.
func (s *Reviews) Answer(answer func(Review) authorizationv1.SubjectAccessReviewStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer = answer
}

// Instead has h answer every review from now on; nil goes back to answering them.
func (s *Reviews) Instead(h http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.instead = h
}

// Asked is every review sent so far, those answered by Instead's handler included.
func (s *Reviews) Asked() []Review {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Review(nil), s.asked...)
}

// Serve answers r when it is a review, and reports whether it was.
func (s *Reviews) Serve(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, Path) {
		return false
	}
	body, _ := io.ReadAll(r.Body)
	// client-go sends it as protobuf, as it does to a real API server.
	obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, nil)
	review, ok := obj.(*authorizationv1.SelfSubjectAccessReview)
	if err != nil || !ok || review.Spec.ResourceAttributes == nil {
		http.Error(w, "not a SelfSubjectAccessReview of a resource", http.StatusBadRequest)
		return true
	}
	asked := Review{
		Token:              strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "),
		ResourceAttributes: *review.Spec.ResourceAttributes,
	}
	s.mu.Lock()
	s.asked = append(s.asked, asked)
	answer, instead := s.answer, s.instead
	s.mu.Unlock()
	if instead != nil {
		instead(w, r)
		return true
	}
	review.Status = authorizationv1.SubjectAccessReviewStatus{Allowed: true}
	if answer != nil {
		review.Status = answer(asked)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(review)
	return true
}

// Status answers with a Kubernetes Status.
func Status(code int, reason string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": reason, "code": code,
			"message": "the-api-servers-own-text",
		})
	}
}
