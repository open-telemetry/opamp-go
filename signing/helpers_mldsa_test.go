//go:build go1.27

package signing

// mldsaAlgorithms is the ML-DSA part of allAlgorithms, available from Go 1.27.
var mldsaAlgorithms = []Algorithm{AlgorithmMLDSA87}
