package insights

import "google.golang.org/protobuf/proto"

// MaxSpecBytes is the largest encoded spec an entry point accepts: ClickHouse's
// default max_query_size. A query carries its spec's values in its text, so a
// larger spec could only become a query ClickHouse won't parse.
const MaxSpecBytes = 256 << 10

// CheckSpecSize refuses a spec, or a request holding a spec's parts, larger than
// MaxSpecBytes, with an InvalidQueryError.
func CheckSpecSize(spec proto.Message) error {
	if proto.Size(spec) > MaxSpecBytes {
		return &InvalidQueryError{Message: "the query is larger than 256 KiB; use fewer events, filters or values"}
	}
	return nil
}
