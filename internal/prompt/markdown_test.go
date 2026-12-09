package prompt

import "testing"

func TestNestMarkdownHeadings(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		minimum int
		want    string
	}{
		{
			name:    "RelativeDepth",
			body:    "# Title\n\n## Section\n\n### Detail\n\n## Other",
			minimum: 3,
			want:    "### Title\n\n#### Section\n\n##### Detail\n\n#### Other",
		},
		{
			name:    "AtMinimum",
			body:    "### Section\n\n#### Detail",
			minimum: 3,
			want:    "### Section\n\n#### Detail",
		},
		{
			name:    "BelowSkillTitle",
			body:    "### Section\n\n#### Detail",
			minimum: 4,
			want:    "#### Section\n\n##### Detail",
		},
		{
			name:    "AlreadyNested",
			body:    "#### Section\n\n##### Detail",
			minimum: 3,
			want:    "#### Section\n\n##### Detail",
		},
		{
			name:    "FencedCode",
			body:    "# Title\n\n```text\n# literal\n```\n\n~~~text\n## also literal\n~~~",
			minimum: 4,
			want:    "#### Title\n\n```text\n# literal\n```\n\n~~~text\n## also literal\n~~~",
		},
		{
			name:    "NoHeadings",
			body:    "prose\n\n#not-a-heading",
			minimum: 4,
			want:    "prose\n\n#not-a-heading",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := NestMarkdownHeadings(tc.body, tc.minimum); got != tc.want {
				t.Errorf("NestMarkdownHeadings() = %q, want %q", got, tc.want)
			}
		})
	}
}
