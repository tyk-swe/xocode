package ui

import (
	"image/color"
	"reflect"
	"testing"

	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
)

func assertAllColorsNonNil(t *testing.T, prefix string, v reflect.Value) {
	t.Helper()
	colorType := reflect.TypeFor[color.Color]()
	for i := range v.NumField() {
		field := v.Type().Field(i)
		val := v.Field(i)
		name := prefix + "." + field.Name
		if field.Type == colorType {
			if val.IsNil() {
				t.Errorf("%s is nil", name)
			}
			continue
		}
		if field.Type.Kind() == reflect.Struct {
			assertAllColorsNonNil(t, name, val)
		}
	}
}

func luminance(c color.Color) float64 {
	r, g, b, _ := c.RGBA()
	return 0.299*float64(r>>8) + 0.587*float64(g>>8) + 0.114*float64(b>>8)
}

func TestLightAndDarkPalettesComplete(t *testing.T) {
	t.Parallel()
	dark := Dark()
	light := Light()

	assertAllColorsNonNil(t, "Dark", reflect.ValueOf(dark))
	assertAllColorsNonNil(t, "Light", reflect.ValueOf(light))

	if dark.IsLight() {
		t.Fatal("Dark().IsLight() = true, want false")
	}
	if !light.IsLight() {
		t.Fatal("Light().IsLight() = false, want true")
	}
	if luminance(light.Screen) <= luminance(light.Text) {
		t.Fatalf("light screen should be brighter than light text")
	}
	if luminance(dark.Text) <= luminance(dark.Screen) {
		t.Fatalf("dark text should be brighter than dark screen")
	}
}

func TestDimAdaptsToLightAndDarkPalettes(t *testing.T) {
	t.Parallel()
	renderCell := func(palette Palette) *uv.Cell {
		canvas := lipgloss.NewCanvas(4, 1)
		text := lipgloss.NewStyle().Foreground(palette.Text).Background(palette.Screen).Render("test")
		uv.NewStyledString(text).Draw(canvas, canvas.Bounds())
		Dim(canvas, canvas.Bounds(), palette)
		return canvas.CellAt(0, 0)
	}

	light := Light()
	lightCell := renderCell(light)
	if lightCell == nil || lightCell.Style.Bg == nil || lightCell.Style.Fg == nil {
		t.Fatalf("expected styled cell after light dim, got %#v", lightCell)
	}
	if luminance(lightCell.Style.Bg) >= luminance(light.Panel) {
		t.Fatalf("dimmed light backdrop (%.1f) should be darker than modal panel (%.1f) for clear separation", luminance(lightCell.Style.Bg), luminance(light.Panel))
	}
	if luminance(lightCell.Style.Bg) <= 150 {
		t.Fatalf("dimmed light backdrop (%.1f) should remain a light scrim rather than turning dark", luminance(lightCell.Style.Bg))
	}

	dark := Dark()
	darkCell := renderCell(dark)
	if darkCell == nil || darkCell.Style.Bg == nil || darkCell.Style.Fg == nil {
		t.Fatalf("expected styled cell after dark dim, got %#v", darkCell)
	}
	if luminance(darkCell.Style.Fg) >= luminance(dark.Text) {
		t.Fatalf("dimmed dark foreground (%.1f) should be darker than dark text (%.1f)", luminance(darkCell.Style.Fg), luminance(dark.Text))
	}
}
