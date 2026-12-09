package option

type GetFileOption struct {
	Page      int
	Limit     int
	OrderBy   string
	Desc      bool
	SearchKey string
}
