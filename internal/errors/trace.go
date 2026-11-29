/*
 * gobot -- a useful discord bot
 *
 * Copyright (C) 2024 Sabafly Developers
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 *
 */

package errors

import (
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/google/uuid"

	"github.com/sabafly/gobot/internal/uuidv7"

	"github.com/disgoorg/disgo/rest"
)

type Error interface {
	error
	File() string
	Stack() string
	DebugInfo() string
	ID() uuid.UUID
}

type errorImpl struct {
	err   error
	file  string
	stack string
	debug string
	id    uuid.UUID
}

var _ Error = (*errorImpl)(nil)

func (e errorImpl) Error() string     { return e.err.Error() }
func (e errorImpl) File() string      { return e.file }
func (e errorImpl) Stack() string     { return e.stack }
func (e errorImpl) DebugInfo() string { return e.debug }
func (e errorImpl) ID() uuid.UUID     { return e.id }

func NewError(err error) Error {
	if err == nil {
		return nil
	}
	return newError(err, 2)
}

func sanitizeForLog(s string) string {
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, "\r", "")
	return s
}

func newError(err error, skip int) *errorImpl {
	if ei, ok := errors.AsType[*errorImpl](err); ok {
		return ei
	}
	pc := make([]uintptr, 10) // at least 1 entry needed
	runtime.Callers(skip, pc)
	f := runtime.FuncForPC(pc[0])
	file, line := f.FileLine(pc[0])
	// TODO: なんかこうトラックIDとか言っていい感じに管理したい…

	// トラッキング
	id := uuidv7.New()

	slog.Error("エラーが生成されました", "err", err, "file", fmt.Sprintf("%s:%d", file, line), "filename", f.Name())
	e := errors.Unwrap(err)
	if e == nil {
		e = err
	}
	var debugInfo string
	if restErr, ok := errors.AsType[*rest.Error](e); ok {
		safeURL := sanitizeForLog(restErr.Request.URL.String())
		safeRqBody := sanitizeForLog(string(restErr.RqBody))
		safeRsBody := sanitizeForLog(string(restErr.RsBody))
		e := fmt.Errorf("%w\nurl: %s\nrq: %s\nrs: %s\nhd: %v", restErr, safeURL, safeRqBody, safeRsBody, restErr.Response.Header)
		slog.Error("request info", "err", e)
		debugInfo = e.Error()
	}
	return &errorImpl{
		err:   err,
		file:  fmt.Sprintf("%s:%d %s\n", file, line, f.Name()),
		stack: string(debug.Stack()),
		debug: debugInfo,
		id:    id,
	}
}

type ErrorWithMessage interface {
	Key() string
}

type errorWithMessageImpl struct {
	*errorImpl
	key string
}

func (e errorWithMessageImpl) Key() string { return e.key }

func NewErrorWithMessage(err error, key string) ErrorWithMessage {
	if err == nil {
		return nil
	}
	return &errorWithMessageImpl{
		errorImpl: newError(err, 3),
		key:       key,
	}
}
