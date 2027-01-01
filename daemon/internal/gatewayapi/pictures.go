package gatewayapi

// Picture operations, as named in the app capability's "ops" lists. They let
// one other machine, named in this host's settings, fetch pages to draw and
// send the pictures back, in pieces. They work as the job operations do, with
// settings and limits of their own. See "Pictures drawn on another machine" in
// docs/gateway.md.
const (
	// OpPictureNext asks for the next piece of work.
	OpPictureNext = "picture-next"
	// OpPictureReport sends back a piece of the result.
	OpPictureReport = "picture-report"
)

// IsPictureOp reports whether op is one of the picture operations.
func IsPictureOp(op string) bool { return op == OpPictureNext || op == OpPictureReport }

// PictureContract is the version of what the picture command is given and
// answers. It changes apart from JobContract.
const PictureContract = 1
