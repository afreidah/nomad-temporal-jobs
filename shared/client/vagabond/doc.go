// Package vagabond is the Vagabond API surface workers need: dispatch a
// registered job, read a run back, list a job's runs with the metadata each
// was given, and cancel one.
//
// Vagabond's own Go client is internal to its module, so this is a small
// hand-rolled client over those routes. Its methods follow the API rather than
// any one worker, so a worker maps its own metadata onto them.
package vagabond
