package ignored

import "io"

func fetch() (string, error)    { return "", io.EOF }
func reversed() (error, string) { return io.EOF, "" }
func plain() error              { return io.EOF }

type customError struct{}

func (*customError) Error() string { return "custom" }
func typed() (int, *customError)   { return 0, nil }

var text, _ = fetch() // want "discarded error result in assignment"

func example() {
	checksum, _ := fetch()         // want "discarded error result in assignment"
	checksum, _ = fetch()          // want "discarded error result in assignment"
	_, checksum = reversed()       // want "discarded error result in assignment"
	number, _ := typed()           // want "discarded error result in assignment"
	_, checksum = plain(), "value" // want "discarded error result in assignment"

	_, err := fetch()
	if err != nil {
		return
	}
	value, _ := map[string]int{}["key"]
	result, _ := any("").(string)
	_, exists := map[string]error{}["key"]
	_, implementsError := any(io.EOF).(error)
	_, _ = fetch()
	_ = plain()
	_, _, _, _, _, _ = checksum, number, value, result, exists, implementsError
}
