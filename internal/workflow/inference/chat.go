package inference

func Chat[Label ~string]() (map[string]Input, []Step[Label]) {
	const tier = "tier"
	inputs := map[string]Input{
		tier: {
			Type: "select", Label: "Intelligence", Default: "auto",
			Options: []Option{
				{Value: "auto", Label: "Automatic", Route: ClassifierRoute},
				{Value: "low", Label: "Low", Pool: "simple"},
				{Value: "medium", Label: "Medium", Pool: "standard"},
				{Value: "high", Label: "High", Pool: "complex"},
				{Value: "max", Label: "Maximum", Pool: "max"},
			},
		},
	}

	return inputs, []Step[Label]{
		{Name: "respond", Type: Direct, PoolFrom: tier},
	}
}
