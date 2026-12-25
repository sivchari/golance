package gap

type Mixed struct{}

func (Mixed) Error() string { return "" }

func NewMixed(b bool) error {
	if b {
		return Mixed{}
	}
	return &Mixed{}
}

type Neither struct{}

func (Neither) Error() string { return "" }

type NeitherPtr struct{}

func (*NeitherPtr) Error() string { return "" }

type OnlyValue struct{}

func (OnlyValue) Error() string { return "" }

var _ error = OnlyValue{}

type OnlyPtr struct{}

func (OnlyPtr) Error() string { return "" }

func NewOnlyPtr() error { return &OnlyPtr{} }

type hidden struct{}

func (hidden) Error() string { return "" }

type Embeds struct{ error }

type Alias = Mixed

type Gen[T any] struct{ v T }

func (Gen[T]) Error() string { return "" }

type Str string

func (s Str) Error() string { return string(s) }

type Declared int

func (Declared) Error() string { return "" }

const ErrDeclared Declared = 1

type MixedAssign struct{}

func (MixedAssign) Error() string { return "" }

var (
	_ error = MixedAssign{}
	_ error = (*MixedAssign)(nil)
)

type MixedArgs struct{}

func (MixedArgs) Error() string { return "" }

func takes(...error) {}

func Use() {
	takes(MixedArgs{})
	m := &MixedArgs{}
	takes(m)
	_ = []error{MixedArgs{}}
	_ = any(MixedArgs{})
}

var _ hidden
