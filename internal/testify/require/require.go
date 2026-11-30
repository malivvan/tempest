// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

// Package require is the subset of github.com/stretchr/testify/require that this
// module uses: the same assertions as package assert, but a failed one stops the
// test through TestingT.FailNow.
package require

import (
	"regexp"
	"time"

	"github.com/malivvan/tempest/internal/testify/assert"
)

// TestingT is the part of *testing.T that assertions report through and that a
// failure stops.
type TestingT interface {
	Errorf(format string, args ...interface{})
	FailNow()
}

func check(t TestingT, ok bool) {
	if !ok {
		t.FailNow()
	}
}

// Equal asserts that expected and actual are equal.
func Equal(t TestingT, expected, actual interface{}, msgAndArgs ...interface{}) {
	check(t, assert.Equal(t, expected, actual, msgAndArgs...))
}

// Equalf is Equal with a printf-style message.
func Equalf(t TestingT, expected, actual interface{}, msg string, args ...interface{}) {
	check(t, assert.Equalf(t, expected, actual, msg, args...))
}

// EqualValues asserts that expected and actual are equal, comparing numbers by
// value rather than by type.
func EqualValues(t TestingT, expected, actual interface{}, msgAndArgs ...interface{}) {
	check(t, assert.EqualValues(t, expected, actual, msgAndArgs...))
}

// NotEqual asserts that expected and actual are not equal.
func NotEqual(t TestingT, expected, actual interface{}, msgAndArgs ...interface{}) {
	check(t, assert.NotEqual(t, expected, actual, msgAndArgs...))
}

// True asserts that value is true.
func True(t TestingT, value bool, msgAndArgs ...interface{}) {
	check(t, assert.True(t, value, msgAndArgs...))
}

// False asserts that value is false.
func False(t TestingT, value bool, msgAndArgs ...interface{}) {
	check(t, assert.False(t, value, msgAndArgs...))
}

// Nil asserts that object is nil.
func Nil(t TestingT, object interface{}, msgAndArgs ...interface{}) {
	check(t, assert.Nil(t, object, msgAndArgs...))
}

// NotNil asserts that object is not nil.
func NotNil(t TestingT, object interface{}, msgAndArgs ...interface{}) {
	check(t, assert.NotNil(t, object, msgAndArgs...))
}

// Empty asserts that object is its type's empty value.
func Empty(t TestingT, object interface{}, msgAndArgs ...interface{}) {
	check(t, assert.Empty(t, object, msgAndArgs...))
}

// NotEmpty asserts that object is not its type's empty value.
func NotEmpty(t TestingT, object interface{}, msgAndArgs ...interface{}) {
	check(t, assert.NotEmpty(t, object, msgAndArgs...))
}

// Zero asserts that object is the zero value of its type.
func Zero(t TestingT, object interface{}, msgAndArgs ...interface{}) {
	check(t, assert.Zero(t, object, msgAndArgs...))
}

// NotZero asserts that object is not the zero value of its type.
func NotZero(t TestingT, object interface{}, msgAndArgs ...interface{}) {
	check(t, assert.NotZero(t, object, msgAndArgs...))
}

// NoError asserts that err is nil.
func NoError(t TestingT, err error, msgAndArgs ...interface{}) {
	check(t, assert.NoError(t, err, msgAndArgs...))
}

// Error asserts that err is not nil.
func Error(t TestingT, err error, msgAndArgs ...interface{}) {
	check(t, assert.Error(t, err, msgAndArgs...))
}

// ErrorIs asserts that err matches target under errors.Is.
func ErrorIs(t TestingT, err, target error, msgAndArgs ...interface{}) {
	check(t, assert.ErrorIs(t, err, target, msgAndArgs...))
}

// NotErrorIs asserts that err does not match target under errors.Is.
func NotErrorIs(t TestingT, err, target error, msgAndArgs ...interface{}) {
	check(t, assert.NotErrorIs(t, err, target, msgAndArgs...))
}

// ErrorAs asserts that errors.As can store err in target.
func ErrorAs(t TestingT, err error, target interface{}, msgAndArgs ...interface{}) {
	check(t, assert.ErrorAs(t, err, target, msgAndArgs...))
}

// EqualError asserts that err is not nil and that its message is expected.
func EqualError(t TestingT, err error, expected string, msgAndArgs ...interface{}) {
	check(t, assert.EqualError(t, err, expected, msgAndArgs...))
}

// Len asserts that object has the given length.
func Len(t TestingT, object interface{}, length int, msgAndArgs ...interface{}) {
	check(t, assert.Len(t, object, length, msgAndArgs...))
}

// Contains asserts that container holds contains.
func Contains(t TestingT, container, contains interface{}, msgAndArgs ...interface{}) {
	check(t, assert.Contains(t, container, contains, msgAndArgs...))
}

// NotContains asserts that container does not hold contains.
func NotContains(t TestingT, container, contains interface{}, msgAndArgs ...interface{}) {
	check(t, assert.NotContains(t, container, contains, msgAndArgs...))
}

// ElementsMatch asserts that listA and listB hold the same elements in any order.
func ElementsMatch(t TestingT, listA, listB interface{}, msgAndArgs ...interface{}) {
	check(t, assert.ElementsMatch(t, listA, listB, msgAndArgs...))
}

// Greater asserts that e1 is greater than e2.
func Greater(t TestingT, e1, e2 interface{}, msgAndArgs ...interface{}) {
	check(t, assert.Greater(t, e1, e2, msgAndArgs...))
}

// GreaterOrEqual asserts that e1 is greater than or equal to e2.
func GreaterOrEqual(t TestingT, e1, e2 interface{}, msgAndArgs ...interface{}) {
	check(t, assert.GreaterOrEqual(t, e1, e2, msgAndArgs...))
}

// Less asserts that e1 is less than e2.
func Less(t TestingT, e1, e2 interface{}, msgAndArgs ...interface{}) {
	check(t, assert.Less(t, e1, e2, msgAndArgs...))
}

// LessOrEqual asserts that e1 is less than or equal to e2.
func LessOrEqual(t TestingT, e1, e2 interface{}, msgAndArgs ...interface{}) {
	check(t, assert.LessOrEqual(t, e1, e2, msgAndArgs...))
}

// Positive asserts that object is a number greater than zero.
func Positive(t TestingT, object interface{}, msgAndArgs ...interface{}) {
	check(t, assert.Positive(t, object, msgAndArgs...))
}

// InDelta asserts that expected and actual differ by at most delta.
func InDelta(t TestingT, expected, actual interface{}, delta float64, msgAndArgs ...interface{}) {
	check(t, assert.InDelta(t, expected, actual, delta, msgAndArgs...))
}

// Same asserts that expected and actual are the same pointer.
func Same(t TestingT, expected, actual interface{}, msgAndArgs ...interface{}) {
	check(t, assert.Same(t, expected, actual, msgAndArgs...))
}

// NotSame asserts that expected and actual are not the same pointer.
func NotSame(t TestingT, expected, actual interface{}, msgAndArgs ...interface{}) {
	check(t, assert.NotSame(t, expected, actual, msgAndArgs...))
}

// WithinDuration asserts that expected and actual are at most delta apart.
func WithinDuration(t TestingT, expected, actual time.Time, delta time.Duration, msgAndArgs ...interface{}) {
	check(t, assert.WithinDuration(t, expected, actual, delta, msgAndArgs...))
}

// IsType asserts that object is exactly the type of expectedType.
func IsType(t TestingT, expectedType, object interface{}, msgAndArgs ...interface{}) {
	check(t, assert.IsType(t, expectedType, object, msgAndArgs...))
}

// Implements asserts that object implements the interface interfaceObject.
func Implements(t TestingT, interfaceObject, object interface{}, msgAndArgs ...interface{}) {
	check(t, assert.Implements(t, interfaceObject, object, msgAndArgs...))
}

// Panics asserts that f panics.
func Panics(t TestingT, f func(), msgAndArgs ...interface{}) {
	check(t, assert.Panics(t, f, msgAndArgs...))
}

// NotPanics asserts that f does not panic.
func NotPanics(t TestingT, f func(), msgAndArgs ...interface{}) {
	check(t, assert.NotPanics(t, f, msgAndArgs...))
}

// Eventually asserts that condition returns true before waitFor elapses.
func Eventually(t TestingT, condition func() bool, waitFor, tick time.Duration, msgAndArgs ...interface{}) {
	check(t, assert.Eventually(t, condition, waitFor, tick, msgAndArgs...))
}

// FileExists asserts that path names an existing file.
func FileExists(t TestingT, path string, msgAndArgs ...interface{}) {
	check(t, assert.FileExists(t, path, msgAndArgs...))
}

// Regexp asserts that str matches rx.
func Regexp(t TestingT, rx *regexp.Regexp, str interface{}, msgAndArgs ...interface{}) {
	check(t, assert.Regexp(t, rx, str, msgAndArgs...))
}
