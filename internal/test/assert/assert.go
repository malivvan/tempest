// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

// Package assert is the subset of github.com/stretchr/testify/assert that this
// module uses. Every function reports through the TestingT and returns whether
// the assertion held, which is what package require builds on.
//
// The comparison rules are the ones testify applies: ObjectsAreEqual treats two
// byte slices with bytes.Equal and everything else with reflect.DeepEqual, the
// numeric assertions accept any Go numeric type, and nil means an untyped nil or
// a nil pointer, map, slice, channel, function or interface.
package assert

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// TestingT is the part of *testing.T that assertions report through.
type TestingT interface {
	Errorf(format string, args ...interface{})
}

// Assertions binds assertions to one TestingT, the value assert.New returns.
type Assertions struct {
	t TestingT
}

// New returns an Assertions bound to t.
func New(t TestingT) *Assertions {
	return &Assertions{t: t}
}

// ObjectsAreEqual reports whether expected and actual are the same value: byte
// slices compare with bytes.Equal, everything else with reflect.DeepEqual.
func ObjectsAreEqual(expected, actual interface{}) bool {
	if expected == nil || actual == nil {
		return expected == actual
	}
	exp, ok := expected.([]byte)
	if !ok {
		return reflect.DeepEqual(expected, actual)
	}
	act, ok := actual.([]byte)
	if !ok {
		return false
	}
	return bytes.Equal(exp, act)
}

// ObjectsAreEqualValues is ObjectsAreEqual, but two values that print the same
// number compare equal even when their Go types differ (an int 1 and a uint64 1
// are equal), which is what require.EqualValues and the counter assertions rely
// on.
func ObjectsAreEqualValues(expected, actual interface{}) bool {
	if ObjectsAreEqual(expected, actual) {
		return true
	}
	ef, okE := toFloat(expected)
	af, okA := toFloat(actual)
	if okE && okA {
		return ef == af
	}
	es, okE := expected.(string)
	as, okA := actual.(string)
	if okE && okA {
		return es == as
	}
	return false
}

func fail(t TestingT, msg string) bool {
	_, file, line, ok := runtime.Caller(2)
	if ok {
		t.Errorf("%s:%d: %s", file, line, msg)
		return false
	}
	t.Errorf("%s", msg)
	return false
}

func message(msgAndArgs ...interface{}) string {
	if len(msgAndArgs) == 0 {
		return ""
	}
	if format, ok := msgAndArgs[0].(string); ok && len(msgAndArgs) > 1 {
		return fmt.Sprintf(format, msgAndArgs[1:]...)
	}
	return fmt.Sprint(msgAndArgs...)
}

func isNil(object interface{}) bool {
	if object == nil {
		return true
	}
	value := reflect.ValueOf(object)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map,
		reflect.Ptr, reflect.Slice, reflect.UnsafePointer:
		return value.IsNil()
	}
	return false
}

func isEmpty(object interface{}) bool {
	if isNil(object) {
		return true
	}
	value := reflect.ValueOf(object)
	switch value.Kind() {
	case reflect.Array, reflect.Chan, reflect.Map, reflect.Slice, reflect.String:
		return value.Len() == 0
	case reflect.Bool:
		return !value.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return value.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return value.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return value.Float() == 0
	}
	return value.IsZero()
}

func lengthOf(object interface{}) int {
	if object == nil {
		return 0
	}
	value := reflect.ValueOf(object)
	switch value.Kind() {
	case reflect.Array, reflect.Chan, reflect.Map, reflect.Slice, reflect.String:
		return value.Len()
	}
	return 0
}

func toFloat(object interface{}) (float64, bool) {
	if object == nil {
		return 0, false
	}
	value := reflect.ValueOf(object)
	switch value.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return float64(value.Int()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return float64(value.Uint()), true
	case reflect.Float32, reflect.Float64:
		return value.Float(), true
	}
	return 0, false
}

// compare orders two values. It returns the comparison, and false when the two
// values are not comparable this way.
func compare(expected, actual interface{}) (int, bool) {
	if e, ok := toFloat(expected); ok {
		a, ok := toFloat(actual)
		if !ok {
			return 0, false
		}
		switch {
		case e < a:
			return -1, true
		case e > a:
			return 1, true
		}
		return 0, true
	}
	if e, ok := expected.(string); ok {
		a, ok := actual.(string)
		if !ok {
			return 0, false
		}
		return strings.Compare(e, a), true
	}
	if e, ok := expected.(time.Time); ok {
		a, ok := actual.(time.Time)
		if !ok {
			return 0, false
		}
		switch {
		case e.Before(a):
			return -1, true
		case e.After(a):
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// Equal asserts that expected and actual are equal.
func Equal(t TestingT, expected, actual interface{}, msgAndArgs ...interface{}) bool {
	if ObjectsAreEqual(expected, actual) {
		return true
	}
	return fail(t, fmt.Sprintf("not equal:\nexpected: %#v\nactual:   %#v%s", expected, actual, suffix(msgAndArgs)))
}

// Equalf is Equal with a printf-style message.
func Equalf(t TestingT, expected, actual interface{}, msg string, args ...interface{}) bool {
	return Equal(t, expected, actual, append([]interface{}{msg}, args...)...)
}

// EqualValues asserts that expected and actual are equal, comparing numbers by
// value rather than by type.
func EqualValues(t TestingT, expected, actual interface{}, msgAndArgs ...interface{}) bool {
	if ObjectsAreEqualValues(expected, actual) {
		return true
	}
	return fail(t, fmt.Sprintf("not equal:\nexpected: %#v\nactual:   %#v%s", expected, actual, suffix(msgAndArgs)))
}

// NotEqual asserts that expected and actual are not equal.
func NotEqual(t TestingT, expected, actual interface{}, msgAndArgs ...interface{}) bool {
	if !ObjectsAreEqual(expected, actual) {
		return true
	}
	return fail(t, fmt.Sprintf("should not be equal: %#v%s", expected, suffix(msgAndArgs)))
}

// True asserts that value is true.
func True(t TestingT, value bool, msgAndArgs ...interface{}) bool {
	if value {
		return true
	}
	return fail(t, "should be true"+suffix(msgAndArgs))
}

// False asserts that value is false.
func False(t TestingT, value bool, msgAndArgs ...interface{}) bool {
	if !value {
		return true
	}
	return fail(t, "should be false"+suffix(msgAndArgs))
}

// Nil asserts that object is nil.
func Nil(t TestingT, object interface{}, msgAndArgs ...interface{}) bool {
	if isNil(object) {
		return true
	}
	return fail(t, fmt.Sprintf("expected nil, got %#v%s", object, suffix(msgAndArgs)))
}

// NotNil asserts that object is not nil.
func NotNil(t TestingT, object interface{}, msgAndArgs ...interface{}) bool {
	if !isNil(object) {
		return true
	}
	return fail(t, "expected a value, got nil"+suffix(msgAndArgs))
}

// Empty asserts that object is its type's empty value (a zero length, a zero
// number or a nil value).
func Empty(t TestingT, object interface{}, msgAndArgs ...interface{}) bool {
	if isEmpty(object) {
		return true
	}
	return fail(t, fmt.Sprintf("expected empty, got %#v%s", object, suffix(msgAndArgs)))
}

// NotEmpty asserts that object is not its type's empty value.
func NotEmpty(t TestingT, object interface{}, msgAndArgs ...interface{}) bool {
	if !isEmpty(object) {
		return true
	}
	return fail(t, "expected a non-empty value"+suffix(msgAndArgs))
}

// Zero asserts that object is the zero value of its type.
func Zero(t TestingT, object interface{}, msgAndArgs ...interface{}) bool {
	if object == nil || reflect.ValueOf(object).IsZero() {
		return true
	}
	return fail(t, fmt.Sprintf("expected zero, got %#v%s", object, suffix(msgAndArgs)))
}

// NotZero asserts that object is not the zero value of its type.
func NotZero(t TestingT, object interface{}, msgAndArgs ...interface{}) bool {
	if object != nil && !reflect.ValueOf(object).IsZero() {
		return true
	}
	return fail(t, fmt.Sprintf("expected a non-zero value, got %#v%s", object, suffix(msgAndArgs)))
}

// NoError asserts that err is nil.
func NoError(t TestingT, err error, msgAndArgs ...interface{}) bool {
	if err == nil {
		return true
	}
	return fail(t, fmt.Sprintf("received unexpected error: %v%s", err, suffix(msgAndArgs)))
}

// Error asserts that err is not nil.
func Error(t TestingT, err error, msgAndArgs ...interface{}) bool {
	if err != nil {
		return true
	}
	return fail(t, "expected an error, got nil"+suffix(msgAndArgs))
}

// ErrorIs asserts that err matches target under errors.Is.
func ErrorIs(t TestingT, err, target error, msgAndArgs ...interface{}) bool {
	if errors.Is(err, target) {
		return true
	}
	return fail(t, fmt.Sprintf("error %v is not %v%s", err, target, suffix(msgAndArgs)))
}

// NotErrorIs asserts that err does not match target under errors.Is.
func NotErrorIs(t TestingT, err, target error, msgAndArgs ...interface{}) bool {
	if !errors.Is(err, target) {
		return true
	}
	return fail(t, fmt.Sprintf("error %v should not be %v%s", err, target, suffix(msgAndArgs)))
}

// ErrorAs asserts that errors.As can store err in target.
func ErrorAs(t TestingT, err error, target interface{}, msgAndArgs ...interface{}) bool {
	if errors.As(err, target) {
		return true
	}
	return fail(t, fmt.Sprintf("error %v is not assignable to %T%s", err, target, suffix(msgAndArgs)))
}

// EqualError asserts that err is not nil and that its message is expected.
func EqualError(t TestingT, err error, expected string, msgAndArgs ...interface{}) bool {
	if err == nil {
		return fail(t, fmt.Sprintf("expected error %q, got nil%s", expected, suffix(msgAndArgs)))
	}
	if err.Error() == expected {
		return true
	}
	return fail(t, fmt.Sprintf("error message:\nexpected: %q\nactual:   %q%s", expected, err.Error(), suffix(msgAndArgs)))
}

// Len asserts that object has the given length.
func Len(t TestingT, object interface{}, length int, msgAndArgs ...interface{}) bool {
	got := lengthOf(object)
	if got == length {
		return true
	}
	return fail(t, fmt.Sprintf("expected length %d, got %d%s", length, got, suffix(msgAndArgs)))
}

// Contains asserts that container holds contains: a substring for a string, a
// key for a map, an element for a slice or array.
func Contains(t TestingT, container, contains interface{}, msgAndArgs ...interface{}) bool {
	if containsElement(container, contains) {
		return true
	}
	return fail(t, fmt.Sprintf("%#v does not contain %#v%s", container, contains, suffix(msgAndArgs)))
}

// NotContains asserts that container does not hold contains.
func NotContains(t TestingT, container, contains interface{}, msgAndArgs ...interface{}) bool {
	if !containsElement(container, contains) {
		return true
	}
	return fail(t, fmt.Sprintf("%#v should not contain %#v%s", container, contains, suffix(msgAndArgs)))
}

func containsElement(container, contains interface{}) bool {
	if container == nil {
		return false
	}
	if s, ok := container.(string); ok {
		return strings.Contains(s, fmt.Sprint(contains))
	}
	if err, ok := container.(error); ok {
		if s, ok := contains.(string); ok {
			return strings.Contains(err.Error(), s)
		}
	}
	value := reflect.ValueOf(container)
	switch value.Kind() {
	case reflect.Map:
		for _, key := range value.MapKeys() {
			if ObjectsAreEqual(key.Interface(), contains) {
				return true
			}
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			if ObjectsAreEqual(value.Index(i).Interface(), contains) {
				return true
			}
		}
	}
	return false
}

// ElementsMatch asserts that listA and listB hold the same elements in any
// order, or the same keys when they are maps.
func ElementsMatch(t TestingT, listA, listB interface{}, msgAndArgs ...interface{}) bool {
	if elementsMatch(listA, listB) {
		return true
	}
	return fail(t, fmt.Sprintf("%#v and %#v do not have the same elements%s", listA, listB, suffix(msgAndArgs)))
}

func elementsMatch(listA, listB interface{}) bool {
	if listA == nil || listB == nil {
		return listA == listB
	}
	a, b := reflect.ValueOf(listA), reflect.ValueOf(listB)
	if a.Kind() != b.Kind() || a.Len() != b.Len() {
		return false
	}
	switch a.Kind() {
	case reflect.Map:
		for _, key := range a.MapKeys() {
			other := b.MapIndex(key)
			if !other.IsValid() || !ObjectsAreEqual(a.MapIndex(key).Interface(), other.Interface()) {
				return false
			}
		}
		return true
	case reflect.Slice, reflect.Array:
		used := make([]bool, b.Len())
		for i := 0; i < a.Len(); i++ {
			found := false
			for j := 0; j < b.Len(); j++ {
				if !used[j] && ObjectsAreEqual(a.Index(i).Interface(), b.Index(j).Interface()) {
					used[j], found = true, true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}
	return ObjectsAreEqual(listA, listB)
}

// Greater asserts that e1 is greater than e2.
func Greater(t TestingT, e1, e2 interface{}, msgAndArgs ...interface{}) bool {
	if cmp, ok := compare(e1, e2); ok && cmp > 0 {
		return true
	}
	return fail(t, fmt.Sprintf("%#v is not greater than %#v%s", e1, e2, suffix(msgAndArgs)))
}

// GreaterOrEqual asserts that e1 is greater than or equal to e2.
func GreaterOrEqual(t TestingT, e1, e2 interface{}, msgAndArgs ...interface{}) bool {
	if cmp, ok := compare(e1, e2); ok && cmp >= 0 {
		return true
	}
	return fail(t, fmt.Sprintf("%#v is not greater than or equal to %#v%s", e1, e2, suffix(msgAndArgs)))
}

// Less asserts that e1 is less than e2.
func Less(t TestingT, e1, e2 interface{}, msgAndArgs ...interface{}) bool {
	if cmp, ok := compare(e1, e2); ok && cmp < 0 {
		return true
	}
	return fail(t, fmt.Sprintf("%#v is not less than %#v%s", e1, e2, suffix(msgAndArgs)))
}

// LessOrEqual asserts that e1 is less than or equal to e2.
func LessOrEqual(t TestingT, e1, e2 interface{}, msgAndArgs ...interface{}) bool {
	if cmp, ok := compare(e1, e2); ok && cmp <= 0 {
		return true
	}
	return fail(t, fmt.Sprintf("%#v is not less than or equal to %#v%s", e1, e2, suffix(msgAndArgs)))
}

// Positive asserts that object is a number greater than zero.
func Positive(t TestingT, object interface{}, msgAndArgs ...interface{}) bool {
	if f, ok := toFloat(object); ok && f > 0 {
		return true
	}
	return fail(t, fmt.Sprintf("%#v is not positive%s", object, suffix(msgAndArgs)))
}

// InDelta asserts that expected and actual differ by at most delta.
func InDelta(t TestingT, expected, actual interface{}, delta float64, msgAndArgs ...interface{}) bool {
	ef, okE := toFloat(expected)
	af, okA := toFloat(actual)
	if okE && okA && diff(ef, af) <= delta {
		return true
	}
	return fail(t, fmt.Sprintf("%#v and %#v differ by more than %v%s", expected, actual, delta, suffix(msgAndArgs)))
}

func diff(a, b float64) float64 {
	if a > b {
		return a - b
	}
	return b - a
}

// Same asserts that expected and actual are the same pointer.
func Same(t TestingT, expected, actual interface{}, msgAndArgs ...interface{}) bool {
	if same(expected, actual) {
		return true
	}
	return fail(t, fmt.Sprintf("%#v and %#v are not the same pointer%s", expected, actual, suffix(msgAndArgs)))
}

// NotSame asserts that expected and actual are not the same pointer.
func NotSame(t TestingT, expected, actual interface{}, msgAndArgs ...interface{}) bool {
	if !same(expected, actual) {
		return true
	}
	return fail(t, fmt.Sprintf("%#v and %#v are the same pointer%s", expected, actual, suffix(msgAndArgs)))
}

func same(expected, actual interface{}) bool {
	if expected == nil || actual == nil {
		return expected == actual
	}
	e, a := reflect.ValueOf(expected), reflect.ValueOf(actual)
	if e.Kind() != reflect.Ptr || a.Kind() != reflect.Ptr {
		return false
	}
	return e.Pointer() == a.Pointer()
}

// WithinDuration asserts that expected and actual are at most delta apart.
func WithinDuration(t TestingT, expected, actual time.Time, delta time.Duration, msgAndArgs ...interface{}) bool {
	if d := expected.Sub(actual); d <= delta && d >= -delta {
		return true
	}
	return fail(t, fmt.Sprintf("%v and %v are not within %v%s", expected, actual, delta, suffix(msgAndArgs)))
}

// IsType asserts that object is exactly the type of expectedType.
func IsType(t TestingT, expectedType, object interface{}, msgAndArgs ...interface{}) bool {
	if expectedType == nil || object == nil {
		return fail(t, "IsType needs two non-nil values"+suffix(msgAndArgs))
	}
	if reflect.TypeOf(expectedType) == reflect.TypeOf(object) {
		return true
	}
	return fail(t, fmt.Sprintf("%T is not %T%s", object, expectedType, suffix(msgAndArgs)))
}

// Implements asserts that object implements the interface interfaceObject.
func Implements(t TestingT, interfaceObject, object interface{}, msgAndArgs ...interface{}) bool {
	if interfaceObject == nil || object == nil {
		return fail(t, "Implements needs two non-nil values"+suffix(msgAndArgs))
	}
	iface := reflect.TypeOf(interfaceObject)
	if iface.Kind() != reflect.Ptr || iface.Elem().Kind() != reflect.Interface {
		return fail(t, fmt.Sprintf("%T is not an interface pointer%s", interfaceObject, suffix(msgAndArgs)))
	}
	if reflect.TypeOf(object).Implements(iface.Elem()) {
		return true
	}
	return fail(t, fmt.Sprintf("%T does not implement %v%s", object, iface.Elem(), suffix(msgAndArgs)))
}

// Panics asserts that f panics.
func Panics(t TestingT, f func(), msgAndArgs ...interface{}) bool {
	if didPanic(f) {
		return true
	}
	return fail(t, "expected a panic"+suffix(msgAndArgs))
}

// NotPanics asserts that f does not panic.
func NotPanics(t TestingT, f func(), msgAndArgs ...interface{}) bool {
	if !didPanic(f) {
		return true
	}
	return fail(t, "unexpected panic"+suffix(msgAndArgs))
}

func didPanic(f func()) (panicked bool) {
	defer func() {
		if recover() != nil {
			panicked = true
		}
	}()
	f()
	return false
}

// Eventually asserts that condition returns true before waitFor elapses, polling
// every tick.
func Eventually(t TestingT, condition func() bool, waitFor time.Duration, tick time.Duration, msgAndArgs ...interface{}) bool {
	deadline := time.Now().Add(waitFor)
	for {
		if condition() {
			return true
		}
		if time.Now().After(deadline) {
			return fail(t, fmt.Sprintf("condition never satisfied within %v%s", waitFor, suffix(msgAndArgs)))
		}
		time.Sleep(tick)
	}
}

// FileExists asserts that path names an existing file (not a directory).
func FileExists(t TestingT, path string, msgAndArgs ...interface{}) bool {
	fi, err := os.Stat(path)
	if err == nil && !fi.IsDir() {
		return true
	}
	return fail(t, fmt.Sprintf("%q is not an existing file%s", path, suffix(msgAndArgs)))
}

// Regexp asserts that str matches rx.
func Regexp(t TestingT, rx *regexp.Regexp, str interface{}, msgAndArgs ...interface{}) bool {
	if rx != nil && rx.MatchString(fmt.Sprint(str)) {
		return true
	}
	return fail(t, fmt.Sprintf("%q does not match %v%s", fmt.Sprint(str), rx, suffix(msgAndArgs)))
}

func suffix(msgAndArgs []interface{}) string {
	if msg := message(msgAndArgs...); msg != "" {
		return ": " + msg
	}
	return ""
}

// The Assertions methods mirror the package functions.
func (a *Assertions) Equal(expected, actual interface{}, msgAndArgs ...interface{}) bool {
	return Equal(a.t, expected, actual, msgAndArgs...)
}

// Equalf is Equal with a printf-style message.
func (a *Assertions) Equalf(expected, actual interface{}, msg string, args ...interface{}) bool {
	return Equalf(a.t, expected, actual, msg, args...)
}

// EqualValues is the method form of EqualValues.
func (a *Assertions) EqualValues(expected, actual interface{}, msgAndArgs ...interface{}) bool {
	return EqualValues(a.t, expected, actual, msgAndArgs...)
}

// NotEqual is the method form of NotEqual.
func (a *Assertions) NotEqual(expected, actual interface{}, msgAndArgs ...interface{}) bool {
	return NotEqual(a.t, expected, actual, msgAndArgs...)
}

// True is the method form of True.
func (a *Assertions) True(value bool, msgAndArgs ...interface{}) bool {
	return True(a.t, value, msgAndArgs...)
}

// False is the method form of False.
func (a *Assertions) False(value bool, msgAndArgs ...interface{}) bool {
	return False(a.t, value, msgAndArgs...)
}

// Nil is the method form of Nil.
func (a *Assertions) Nil(object interface{}, msgAndArgs ...interface{}) bool {
	return Nil(a.t, object, msgAndArgs...)
}

// NotNil is the method form of NotNil.
func (a *Assertions) NotNil(object interface{}, msgAndArgs ...interface{}) bool {
	return NotNil(a.t, object, msgAndArgs...)
}

// Empty is the method form of Empty.
func (a *Assertions) Empty(object interface{}, msgAndArgs ...interface{}) bool {
	return Empty(a.t, object, msgAndArgs...)
}

// NotEmpty is the method form of NotEmpty.
func (a *Assertions) NotEmpty(object interface{}, msgAndArgs ...interface{}) bool {
	return NotEmpty(a.t, object, msgAndArgs...)
}

// Zero is the method form of Zero.
func (a *Assertions) Zero(object interface{}, msgAndArgs ...interface{}) bool {
	return Zero(a.t, object, msgAndArgs...)
}

// NotZero is the method form of NotZero.
func (a *Assertions) NotZero(object interface{}, msgAndArgs ...interface{}) bool {
	return NotZero(a.t, object, msgAndArgs...)
}

// NoError is the method form of NoError.
func (a *Assertions) NoError(err error, msgAndArgs ...interface{}) bool {
	return NoError(a.t, err, msgAndArgs...)
}

// Error is the method form of Error.
func (a *Assertions) Error(err error, msgAndArgs ...interface{}) bool {
	return Error(a.t, err, msgAndArgs...)
}

// ErrorIs is the method form of ErrorIs.
func (a *Assertions) ErrorIs(err, target error, msgAndArgs ...interface{}) bool {
	return ErrorIs(a.t, err, target, msgAndArgs...)
}

// NotErrorIs is the method form of NotErrorIs.
func (a *Assertions) NotErrorIs(err, target error, msgAndArgs ...interface{}) bool {
	return NotErrorIs(a.t, err, target, msgAndArgs...)
}

// ErrorAs is the method form of ErrorAs.
func (a *Assertions) ErrorAs(err error, target interface{}, msgAndArgs ...interface{}) bool {
	return ErrorAs(a.t, err, target, msgAndArgs...)
}

// EqualError is the method form of EqualError.
func (a *Assertions) EqualError(err error, expected string, msgAndArgs ...interface{}) bool {
	return EqualError(a.t, err, expected, msgAndArgs...)
}

// Len is the method form of Len.
func (a *Assertions) Len(object interface{}, length int, msgAndArgs ...interface{}) bool {
	return Len(a.t, object, length, msgAndArgs...)
}

// Contains is the method form of Contains.
func (a *Assertions) Contains(container, contains interface{}, msgAndArgs ...interface{}) bool {
	return Contains(a.t, container, contains, msgAndArgs...)
}

// NotContains is the method form of NotContains.
func (a *Assertions) NotContains(container, contains interface{}, msgAndArgs ...interface{}) bool {
	return NotContains(a.t, container, contains, msgAndArgs...)
}

// ElementsMatch is the method form of ElementsMatch.
func (a *Assertions) ElementsMatch(listA, listB interface{}, msgAndArgs ...interface{}) bool {
	return ElementsMatch(a.t, listA, listB, msgAndArgs...)
}

// Greater is the method form of Greater.
func (a *Assertions) Greater(e1, e2 interface{}, msgAndArgs ...interface{}) bool {
	return Greater(a.t, e1, e2, msgAndArgs...)
}

// GreaterOrEqual is the method form of GreaterOrEqual.
func (a *Assertions) GreaterOrEqual(e1, e2 interface{}, msgAndArgs ...interface{}) bool {
	return GreaterOrEqual(a.t, e1, e2, msgAndArgs...)
}

// Less is the method form of Less.
func (a *Assertions) Less(e1, e2 interface{}, msgAndArgs ...interface{}) bool {
	return Less(a.t, e1, e2, msgAndArgs...)
}

// LessOrEqual is the method form of LessOrEqual.
func (a *Assertions) LessOrEqual(e1, e2 interface{}, msgAndArgs ...interface{}) bool {
	return LessOrEqual(a.t, e1, e2, msgAndArgs...)
}

// Positive is the method form of Positive.
func (a *Assertions) Positive(object interface{}, msgAndArgs ...interface{}) bool {
	return Positive(a.t, object, msgAndArgs...)
}

// InDelta is the method form of InDelta.
func (a *Assertions) InDelta(expected, actual interface{}, delta float64, msgAndArgs ...interface{}) bool {
	return InDelta(a.t, expected, actual, delta, msgAndArgs...)
}

// Same is the method form of Same.
func (a *Assertions) Same(expected, actual interface{}, msgAndArgs ...interface{}) bool {
	return Same(a.t, expected, actual, msgAndArgs...)
}

// NotSame is the method form of NotSame.
func (a *Assertions) NotSame(expected, actual interface{}, msgAndArgs ...interface{}) bool {
	return NotSame(a.t, expected, actual, msgAndArgs...)
}

// WithinDuration is the method form of WithinDuration.
func (a *Assertions) WithinDuration(expected, actual time.Time, delta time.Duration, msgAndArgs ...interface{}) bool {
	return WithinDuration(a.t, expected, actual, delta, msgAndArgs...)
}

// IsType is the method form of IsType.
func (a *Assertions) IsType(expectedType, object interface{}, msgAndArgs ...interface{}) bool {
	return IsType(a.t, expectedType, object, msgAndArgs...)
}

// Implements is the method form of Implements.
func (a *Assertions) Implements(interfaceObject, object interface{}, msgAndArgs ...interface{}) bool {
	return Implements(a.t, interfaceObject, object, msgAndArgs...)
}

// Panics is the method form of Panics.
func (a *Assertions) Panics(f func(), msgAndArgs ...interface{}) bool {
	return Panics(a.t, f, msgAndArgs...)
}

// NotPanics is the method form of NotPanics.
func (a *Assertions) NotPanics(f func(), msgAndArgs ...interface{}) bool {
	return NotPanics(a.t, f, msgAndArgs...)
}

// Eventually is the method form of Eventually.
func (a *Assertions) Eventually(condition func() bool, waitFor, tick time.Duration, msgAndArgs ...interface{}) bool {
	return Eventually(a.t, condition, waitFor, tick, msgAndArgs...)
}

// FileExists is the method form of FileExists.
func (a *Assertions) FileExists(path string, msgAndArgs ...interface{}) bool {
	return FileExists(a.t, path, msgAndArgs...)
}

// Regexp is the method form of Regexp.
func (a *Assertions) Regexp(rx *regexp.Regexp, str interface{}, msgAndArgs ...interface{}) bool {
	return Regexp(a.t, rx, str, msgAndArgs...)
}
