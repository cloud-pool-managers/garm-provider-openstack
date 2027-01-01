package hcl2eval

// The evaluation budget. A document may be evaluated at every boot, before any
// once-per-instance marker can gate anything, so evaluation itself must be
// bounded, not only its result: a few kilobytes of source can otherwise ask for
// gigabytes (a chain of locals that each double the previous, a format width of
// 200 million, a 1000 x 1000 product, a nested for).

// Defaults of Limits. They are the values guest-init shipped with, unchanged.
const (
	// DefaultMaxInput caps the source of one document.
	DefaultMaxInput = 65535
	// DefaultMaxEvalBytes is the total budget of one Load call: the sum, over
	// every value produced during evaluation (each template part, local,
	// collection element, function result, for-expression iteration), of its size
	// plus the per-value overhead. Whatever the source does, evaluation holds at
	// most about this much, and does at most this much work.
	DefaultMaxEvalBytes = 16 << 20
	// DefaultMaxValueBytes caps the size of one value (a local, a function result).
	DefaultMaxValueBytes = 2 << 20
	// DefaultMaxProduct caps the element count of setproduct's result.
	DefaultMaxProduct = 1 << 12
	// DefaultMaxFormatWidth caps every width and precision of format and formatlist.
	DefaultMaxFormatWidth = 4096
	// DefaultMaxNumberExp bounds the binary exponent of a number: cty numbers
	// have arbitrary precision and an exponent of about 6e8, so
	// jsonencode(1e30000000) is a 52-byte document that formats 30 million
	// digits. Beyond the float64 range (2^1024) a number is refused, as a value
	// and as an argument.
	DefaultMaxNumberExp = 1100
	// DefaultMaxPattern and DefaultMaxSubject cap a regular expression and the
	// text it runs on; DefaultMaxRegexWork caps the sum, over every call, of
	// pattern length x subject length: Go's matcher is linear in each, so that
	// product is the work.
	DefaultMaxPattern   = 512
	DefaultMaxSubject   = 64 << 10
	DefaultMaxRegexWork = 1 << 26
)

// valueOverhead is charged per value on top of its payload: a cty value, and the
// evaluation context the HCL for-expression builds for each iteration, are far
// larger than the bytes they carry. It is not a knob.
const valueOverhead = 256

// Limits are the evaluation bounds. A zero field means its Default value, so the
// zero Limits is the shipped policy; a field can only be set to a positive value
// (there is no "unlimited").
type Limits struct {
	MaxInput       int   // bytes of source
	MaxEvalBytes   int64 // total of all values produced
	MaxValueBytes  int64 // one value
	MaxProduct     int64 // elements of setproduct's result
	MaxFormatWidth int64 // one width or precision of format / formatlist
	MaxNumberExp   int   // binary exponent of a number, either sign
	MaxPattern     int   // bytes of a regular expression
	MaxSubject     int   // bytes of the text a regular expression runs on
	MaxRegexWork   int64 // sum of pattern x subject over every call
}

// DefaultLimits returns the shipped policy.
func DefaultLimits() Limits {
	return Limits{
		MaxInput:       DefaultMaxInput,
		MaxEvalBytes:   DefaultMaxEvalBytes,
		MaxValueBytes:  DefaultMaxValueBytes,
		MaxProduct:     DefaultMaxProduct,
		MaxFormatWidth: DefaultMaxFormatWidth,
		MaxNumberExp:   DefaultMaxNumberExp,
		MaxPattern:     DefaultMaxPattern,
		MaxSubject:     DefaultMaxSubject,
		MaxRegexWork:   DefaultMaxRegexWork,
	}
}

// Resolved returns l with every zero or negative field replaced by its default.
func (l Limits) Resolved() Limits {
	d := DefaultLimits()
	if l.MaxInput <= 0 {
		l.MaxInput = d.MaxInput
	}
	if l.MaxEvalBytes <= 0 {
		l.MaxEvalBytes = d.MaxEvalBytes
	}
	if l.MaxValueBytes <= 0 {
		l.MaxValueBytes = d.MaxValueBytes
	}
	if l.MaxProduct <= 0 {
		l.MaxProduct = d.MaxProduct
	}
	if l.MaxFormatWidth <= 0 {
		l.MaxFormatWidth = d.MaxFormatWidth
	}
	if l.MaxNumberExp <= 0 {
		l.MaxNumberExp = d.MaxNumberExp
	}
	if l.MaxPattern <= 0 {
		l.MaxPattern = d.MaxPattern
	}
	if l.MaxSubject <= 0 {
		l.MaxSubject = d.MaxSubject
	}
	if l.MaxRegexWork <= 0 {
		l.MaxRegexWork = d.MaxRegexWork
	}
	return l
}
