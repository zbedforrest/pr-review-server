package runconfig

import "testing"

func TestSizeWallClockSecondsRaisesTheLiteBudgetForLargeDiffs(t *testing.T) {
	lite, err := Expand(ProfileLite, Effective{})
	if err != nil {
		t.Fatal(err)
	}
	for lines, want := range map[int]int{0: 0, 799: 0, 800: 480, 1000: 480, 1499: 480, 1500: 600, 2999: 600, 3000: 900, 20000: 900} {
		if got := SizeWallClockSeconds(lite, lines); got != want {
			t.Errorf("SizeWallClockSeconds(lite, %d) = %d, want %d", lines, got, want)
		}
	}
	classic, _ := Expand(ProfileLiteClassic, Effective{})
	if got := SizeWallClockSeconds(classic, 1000); got != 480 {
		t.Errorf("the lite_classic fallback scales at 1000 lines: %d", got)
	}
	if got := SizeWallClockSeconds(classic, 3000); got != 900 {
		t.Errorf("the lite_classic fallback scales too: %d", got)
	}
}

func TestSizeWallClockSecondsLeavesAChosenWallClockAlone(t *testing.T) {
	lite, _ := Expand(ProfileLite, Effective{})
	lite.Agent.WallClockSeconds = 420
	if got := SizeWallClockSeconds(lite, 5000); got != 0 {
		t.Errorf("a caller-chosen wall clock must stand: %d", got)
	}
	full, _ := Expand(ProfileFull, Effective{Agent: Agent{WallClockSeconds: 900}})
	if got := SizeWallClockSeconds(full, 5000); got != 0 {
		t.Errorf("full keeps its own budget: %d", got)
	}
}
