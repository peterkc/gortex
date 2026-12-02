// Disposable CI overlay observer. Never land.
package graph

// Installed once in the dedicated worker before extraction, nil otherwise.
var W3K1Emission func(string, []byte, int, int, string, int, int, *Edge)
