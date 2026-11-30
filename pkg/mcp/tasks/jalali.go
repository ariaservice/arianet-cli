package tasks

import (
	"strconv"
	"time"
)

// Tehran is the calendar Arianet bills in: a day, a month and a billing
// cycle are Tehran's (the Solar Hijri month).
var Tehran = func() *time.Location {
	if loc, err := time.LoadLocation("Asia/Tehran"); err == nil {
		return loc
	}
	return time.FixedZone("Asia/Tehran", 3*3600+1800)
}()

// jalaliMonthNames are the Solar Hijri months, Farvardin first.
var jalaliMonthNames = [12]string{"فروردین", "اردیبهشت", "خرداد", "تیر", "مرداد", "شهریور", "مهر", "آبان", "آذر", "دی", "بهمن", "اسفند"}

// div is integer division rounding toward zero, as the conversion needs.
func div(a, b int) int { return a / b }

// toJalali converts a Gregorian date (jalaali-js, Borkowski's algorithm).
func toJalali(gy, gm, gd int) (jy, jm, jd int) {
	return d2j(g2d(gy, gm, gd))
}

// fromJalali converts a Solar Hijri date to the Gregorian calendar.
func fromJalali(jy, jm, jd int) (gy, gm, gd int) {
	return d2g(j2d(jy, jm, jd))
}

// jalCal answers the leap offset, the Gregorian year and the day of March of
// Farvardin 1 of the Jalali year jy.
func jalCal(jy int) (leap, gy, march int) {
	breaks := []int{-61, 9, 38, 199, 426, 686, 756, 818, 1111, 1181, 1210, 1635, 2060, 2097, 2192, 2262, 2324, 2394, 2456, 3178}
	bl := len(breaks)
	gy = jy + 621
	leapJ := -14
	jp := breaks[0]
	var jump int
	for i := 1; i < bl; i++ {
		jm := breaks[i]
		jump = jm - jp
		if jy < jm {
			break
		}
		leapJ += div(jump, 33)*8 + div(jump%33, 4)
		jp = jm
	}
	n := jy - jp
	leapJ += div(n, 33)*8 + div(n%33+3, 4)
	if jump%33 == 4 && jump-n == 4 {
		leapJ++
	}
	leapG := div(gy, 4) - div((div(gy, 100)+1)*3, 4) - 150
	march = 20 + leapJ - leapG
	if jump-n < 6 {
		n = n - jump + div(jump+4, 33)*33
	}
	leap = ((n+1)%33 - 1) % 4
	if leap == -1 {
		leap = 4
	}
	return leap, gy, march
}

func j2d(jy, jm, jd int) int {
	_, gy, march := jalCal(jy)
	return g2d(gy, 3, march) + (jm-1)*31 - div(jm, 7)*(jm-7) + jd - 1
}

func d2j(jdn int) (jy, jm, jd int) {
	gy, _, _ := d2g(jdn)
	jy = gy - 621
	leap, _, march := jalCal(jy)
	jdn1f := g2d(gy, 3, march)
	k := jdn - jdn1f
	if k >= 0 {
		if k <= 185 {
			return jy, 1 + div(k, 31), k%31 + 1
		}
		k -= 186
	} else {
		jy--
		k += 179
		if leap == 1 {
			k++
		}
	}
	return jy, 7 + div(k, 30), k%30 + 1
}

func g2d(gy, gm, gd int) int {
	d := div((gy+div(gm-8, 6)+100100)*1461, 4) + div(153*((gm+9)%12)+2, 5) + gd - 34840408
	return d - div(div(gy+100100+div(gm-8, 6), 100)*3, 4) + 752
}

func d2g(jdn int) (gy, gm, gd int) {
	j := 4*jdn + 139361631
	j = j + div(div(4*jdn+183187720, 146097)*3, 4)*4 - 3908
	i := div(j%1461, 4)*5 + 308
	gd = div(i%153, 5) + 1
	gm = div(i, 153)%12 + 1
	gy = div(j, 1461) - 100100 + div(8-gm, 6)
	return gy, gm, gd
}

// jalaliMonthStart is the first instant of the Jalali month that is offset
// months from the one holding t (Tehran time), and the month's name.
func jalaliMonthStart(t time.Time, offset int) (time.Time, string) {
	t = t.In(Tehran)
	jy, jm, _ := toJalali(t.Year(), int(t.Month()), t.Day())
	jm += offset
	for jm < 1 {
		jm += 12
		jy--
	}
	for jm > 12 {
		jm -= 12
		jy++
	}
	gy, gm, gd := fromJalali(jy, jm, 1)
	return time.Date(gy, time.Month(gm), gd, 0, 0, 0, 0, Tehran), jalaliMonthNames[jm-1] + " " + persianDigits(jy)
}

// jalaliDate is t's Tehran date in the Solar Hijri calendar (1405-09-09).
func jalaliDate(t time.Time) string {
	t = t.In(Tehran)
	jy, jm, jd := toJalali(t.Year(), int(t.Month()), t.Day())
	return persianDigits(jy) + "/" + persianDigits2(jm) + "/" + persianDigits2(jd)
}

func persianDigits(n int) string {
	const fa = "۰۱۲۳۴۵۶۷۸۹"
	digits := []rune(fa)
	var out []rune
	for _, c := range strconv.Itoa(n) {
		if c >= '0' && c <= '9' {
			out = append(out, digits[c-'0'])
		} else {
			out = append(out, c)
		}
	}
	return string(out)
}

func persianDigits2(n int) string {
	if n < 10 {
		return persianDigits(0) + persianDigits(n)
	}
	return persianDigits(n)
}
