package catalog

// Verbs on a type.
const (
	VerbList   = "list"
	VerbGet    = "get"
	VerbCreate = "create"
	VerbUpdate = "update"
	VerbDelete = "delete"
	VerbImport = "import"
	VerbRead   = "read" // data sources
)

// Safety classes, safest first.
const (
	ReadOnly    = "read-only"
	Mutating    = "mutating"
	Destructive = "destructive"
)

// Safety is how a verb affects real infrastructure. An update that
// replaces a resource is destructive too; the plan says so.
func Safety(verb string) string {
	switch verb {
	case VerbList, VerbGet, VerbRead:
		return ReadOnly
	case VerbDelete:
		return Destructive
	}
	return Mutating
}

// Verbs lists what a type supports.
func (t *Type) Verbs() []string {
	var v []string
	if t.IsResource {
		v = append(v, VerbList, VerbGet, VerbCreate, VerbUpdate, VerbDelete, VerbImport)
	}
	if t.IsData {
		v = append(v, VerbRead)
	}
	return v
}
