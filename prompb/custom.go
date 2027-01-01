// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package prompb

import (
	"sync"
)

func (r *ChunkedReadResponse) PooledMarshal(p *sync.Pool) ([]byte, error) {
	return pooledMarshal(r, p)
}

func (r *ChunkedReadResponseV2) PooledMarshal(p *sync.Pool) ([]byte, error) {
	return pooledMarshal(r, p)
}

type sizedMarshaller interface {
	Size() int
	MarshalToSizedBuffer([]byte) (int, error)
	Marshal() ([]byte, error)
}

func pooledMarshal(r sizedMarshaller, p *sync.Pool) ([]byte, error) {
	if p != nil {
		size := r.Size()
		if data, ok := p.Get().(*[]byte); ok && cap(*data) >= size {
			n, err := r.MarshalToSizedBuffer((*data)[:size])
			if err != nil {
				return nil, err
			}
			return (*data)[:n], nil
		}
	}
	return r.Marshal()
}
