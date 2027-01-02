package accounting

import (
	"slices"
)

type CostTotals = Totals

type ModelCost struct {
	CostTotals
	Name  string     `json:"name"`
	Lines []CostLine `json:"lines"`
}

const PriceUnit = 1_000_000

func (model *ModelCost) AddLine(charge *Totals, item string, count int64, rate *float64) float64 {
	if count == 0 {
		return 0
	}

	index := slices.IndexFunc(model.Lines, func(line CostLine) bool { return line.Item == item })
	if index < 0 {
		index = len(model.Lines)
		model.Lines = append(model.Lines, CostLine{Item: item})
	}

	line := &model.Lines[index]
	charge.Tokens += count
	line.Tokens += count
	if rate == nil {
		line.UnpricedTokens += count
		charge.UnpricedTokens += count
		return 0
	}

	amount := float64(count) * *rate / PriceUnit
	line.Estimated += amount
	charge.Estimated += amount
	return amount
}
