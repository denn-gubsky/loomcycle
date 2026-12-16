import { knowledgeDocuments } from "./knowledge/documents";
import { knowledgeOntology } from "./knowledge/ontology";
import { knowledgeReview } from "./knowledge/review";
import { knowledgeSync } from "./knowledge/sync";
import { knowledgeStudio } from "./knowledge/studio";

// English for the knowledge area (RFC HQ P8c): documents, paths, memory,
// volumes, the ontology and the review queue. Split in three files to stay
// readable; every key starts "knowledge.".
export const knowledge = { ...knowledgeDocuments, ...knowledgeOntology, ...knowledgeReview, ...knowledgeSync, ...knowledgeStudio } as const;
