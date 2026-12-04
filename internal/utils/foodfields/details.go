package foodfields

import "strings"

// Details holds optional food editor fields shared by the food domain and FatSecret client.
type Details struct {
	BrandName          *string
	BrandType          *string
	Sharing            *string
	ServingAmount      *float64
	ServingUnit        *string
	SaturatedFat       *float64
	TransFat           *float64
	PolyunsaturatedFat *float64
	MonounsaturatedFat *float64
	Cholesterol        *float64
	Sodium             *float64
	Fiber              *float64
	Sugar              *float64
	AddedSugars        *float64
	VitaminD           *float64
	VitaminDUnit       *string
	Calcium            *float64
	CalciumUnit        *string
	Iron               *float64
	IronUnit           *string
	Potassium          *float64
	PotassiumUnit      *string
	VitaminA           *float64
	VitaminC           *float64
	Tags               []string
	Notes              *string
}

func (d Details) Normalized() Details {
	if d.BrandName != nil {
		d.BrandName = new(strings.TrimSpace(*d.BrandName))
	}
	if d.Notes != nil {
		d.Notes = new(strings.TrimSpace(*d.Notes))
	}

	return d
}

func (d Details) Empty() bool {
	return d.BrandName == nil && d.BrandType == nil && d.Sharing == nil &&
		d.ServingAmount == nil && d.ServingUnit == nil && d.SaturatedFat == nil &&
		d.TransFat == nil && d.PolyunsaturatedFat == nil && d.MonounsaturatedFat == nil &&
		d.Cholesterol == nil && d.Sodium == nil && d.Fiber == nil &&
		d.Sugar == nil && d.AddedSugars == nil && d.VitaminD == nil &&
		d.VitaminDUnit == nil && d.Calcium == nil && d.CalciumUnit == nil &&
		d.Iron == nil && d.IronUnit == nil && d.Potassium == nil &&
		d.PotassiumUnit == nil && d.VitaminA == nil && d.VitaminC == nil &&
		d.Tags == nil && d.Notes == nil
}
