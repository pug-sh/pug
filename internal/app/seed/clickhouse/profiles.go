package seed

import (
	"fmt"
	"math/rand/v2"
	"strings"
)

// Customers of the Pug & Pals demo store are, naturally, dogs.
var firstNames = []string{
	"Biscuit", "Luna", "Max", "Bella", "Charlie", "Cooper", "Daisy", "Milo",
	"Rosie", "Teddy", "Winnie", "Ziggy", "Peanut", "Waffles", "Mochi",
	"Noodle", "Pickles", "Pepper", "Olive", "Hazel", "Gus", "Bruno",
	"Frankie", "Archie", "Poppy", "Maple", "Clover", "Scout", "Pretzel",
	"Banjo",
}

var lastNames = []string{
	"Barksdale", "Waggins", "Pawson", "McFluff", "Von Woof", "Sniffington",
	"Wigglesworth", "Beagleton", "Scruffins", "Fetcher", "Pugsley",
	"Furbanks", "Houndstooth", "Barkley", "Snoots", "Goodboy", "Droolittle",
	"Zoomies", "Borkman", "Floofington",
}

// Reserved .example TLD (RFC 6761) so demo emails can never resolve.
var emailDomains = []string{"barkmail.example", "woofhub.example", "fetchmail.example", "pugmail.example", "tailmail.example"}

var streetNames = []string{
	"Main St", "Oak Ave", "Maple Dr", "Park Blvd", "Cedar Ln",
	"Elm St", "Pine Rd", "Washington Ave", "Lake Dr", "Hill Ct",
}

// Weighted breeds: this is a pug company, the demo skews accordingly.
var breeds = []struct {
	name   string
	size   string
	weight int
}{
	{"Pug", "small", 12},
	{"Mixed (Best Kind)", "medium", 10},
	{"Golden Retriever", "large", 8},
	{"Labrador Retriever", "large", 8},
	{"French Bulldog", "small", 7},
	{"Corgi", "small", 6},
	{"Shiba Inu", "medium", 5},
	{"Beagle", "medium", 5},
	{"Dachshund", "small", 5},
	{"Border Collie", "medium", 4},
	{"Australian Shepherd", "medium", 4},
	{"Chihuahua", "small", 4},
	{"Siberian Husky", "large", 4},
	{"Pomeranian", "small", 3},
	{"Great Dane", "large", 2},
}

var favoriteTreats = []string{
	"Peanut Butter Training Bites", "Bully Sticks", "Sweet Potato Jerky",
	"Freeze-Dried Liver Treats", "Dental Chews", "Cheese (forbidden)",
	"Whatever the human is eating",
}

var breedWeights = func() (out []int) {
	for _, b := range breeds {
		out = append(out, b.weight)
	}
	return out
}()

// DogProfile draws a customer's profile properties from r, and whether the shop
// knows them by an id of its own, as it does about 60%. number goes into the
// email address of those who have one.
func DogProfile(r *rand.Rand, number int, city, country string, member bool) (props map[string]any, identified bool) {
	first := firstNames[r.IntN(len(firstNames))]
	last := lastNames[r.IntN(len(lastNames))]
	breed := breeds[weightedIndexR(r, breedWeights)]
	props = map[string]any{
		"name":     first + " " + last,
		"breed":    breed.name,
		"dog_size": breed.size,
		"city":     city,
		"country":  country,
	}
	if member {
		props["pug_club"] = true
	}
	identified = r.Float32() < 0.60

	// ~20% of profiles carry richer CRM-ish fields.
	if r.Float32() < 0.20 {
		props["first_name"] = first
		props["last_name"] = last
		props["favorite_treat"] = favoriteTreats[r.IntN(len(favoriteTreats))]
		props["age_years"] = 1 + r.IntN(12)

		if r.Float32() < 0.70 {
			props["email"] = fmt.Sprintf("%s.%s%d@%s",
				strings.ToLower(first),
				strings.ReplaceAll(strings.ToLower(last), " ", ""), number,
				emailDomains[r.IntN(len(emailDomains))],
			)
		}
		if r.Float32() < 0.30 {
			props["address"] = fmt.Sprintf("%d %s, %s",
				r.IntN(9900)+100,
				streetNames[r.IntN(len(streetNames))],
				city,
			)
		}
	}
	return props, identified
}
