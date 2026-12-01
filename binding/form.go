// Copyright 2014 Manu Martinez-Almeida. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

package binding

import (
	"errors"
	"net/http"
)

const defaultMemory = 32 << 20

type (
	formBinding          struct{}
	formPostBinding      struct{}
	formMultipartBinding struct{}
)

func (formBinding) Name() string {
	return "form"
}

func (formBinding) Bind(req *http.Request, obj any) error {
	if err := req.ParseForm(); err != nil {
		return err
	}
	if err := req.ParseMultipartForm(defaultMemory); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		return err
	}
	return bindFormValues(obj, req.Form, EnableFormDisallowUnknownFields)
}

func (formPostBinding) Name() string {
	return "form-urlencoded"
}

func (formPostBinding) Bind(req *http.Request, obj any) error {
	if err := req.ParseForm(); err != nil {
		return err
	}
	return bindFormValues(obj, req.PostForm, EnableFormDisallowUnknownFields)
}

func (formMultipartBinding) Name() string {
	return "multipart/form-data"
}

func (formMultipartBinding) Bind(req *http.Request, obj any) error {
	if err := req.ParseMultipartForm(defaultMemory); err != nil {
		return err
	}
	return bindMultipartValues(obj, req, EnableFormDisallowUnknownFields)
}

// strictFormBinding is a form binding that always rejects request keys which
// are unknown to the destination struct, independently of
// EnableFormDisallowUnknownFields. All locatable field errors are collected
// and returned together as FieldErrors.
type strictFormBinding struct{}

func (strictFormBinding) Name() string {
	return "strict-form"
}

func (strictFormBinding) Bind(req *http.Request, obj any) error {
	if err := req.ParseForm(); err != nil {
		return err
	}
	if err := req.ParseMultipartForm(defaultMemory); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		return err
	}
	// A multipart request carries values in MultipartForm; ParseMultipartForm
	// above has populated it. Prefer the multipart pipeline when file parts
	// or multipart values are present, otherwise bind the merged Form map.
	if req.MultipartForm != nil {
		return bindMultipartValues(obj, req, true)
	}
	return bindFormValues(obj, req.Form, true)
}
