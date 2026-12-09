package dispatch

import "patel.codes/llm/internal/llm"

type EffortSelector string

const EffortInherit EffortSelector = "inherit"

func EffortStrings() []string {
	return []string{string(EffortInherit), string(llm.EffortNone), string(llm.EffortMinimal), string(llm.EffortLow), string(llm.EffortMedium), string(llm.EffortHigh), string(llm.EffortXHigh), string(llm.EffortMax)}
}

func (e EffortSelector) Valid() bool {
	return e == EffortInherit || llm.Effort(e).Valid()
}

func (e EffortSelector) Resolve(inherited llm.Effort) llm.Effort {
	if e == EffortInherit {
		return inherited
	}
	return llm.Effort(e)
}
