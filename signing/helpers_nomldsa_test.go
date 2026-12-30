//go:build !go1.27

package signing

// mldsaAlgorithms is empty: ML-DSA requires Go 1.27 or later.
var mldsaAlgorithms []Algorithm
