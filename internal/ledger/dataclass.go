package ledger

// AnnotationDataClass: the symptom annotation on a case the platform saved with an outcome (server
// ledger.cases): the recording instance's data_class — synthetic | personal | production. A consumer that admits
// data by class (remedy learn --admit-data-class) reads it; an alert cannot set it (the intake drops every
// annotation with the prefix "remedy.").
const AnnotationDataClass = "remedy.data_class"

// DataClasses: the known data classes, narrowest first.
var DataClasses = []string{"synthetic", "personal", "production"}
